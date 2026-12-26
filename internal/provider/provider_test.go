// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package provider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	commonErrors "github.com/cloudbase/garm-provider-common/errors"
	commonParams "github.com/cloudbase/garm-provider-common/params"

	"github.com/Impre-visible/garm-provider-proxmox/internal/cloudinit"
	"github.com/Impre-visible/garm-provider-proxmox/internal/config"
	"github.com/Impre-visible/garm-provider-proxmox/internal/pve"
	"github.com/Impre-visible/garm-provider-proxmox/internal/pvefake"
)

const (
	tokenID      = "garm@pve!provider"
	tokenSecret  = "11111111-2222-3333-4444-555555555555"
	controllerID = "f9286791-1589-4f39-a106-5b68c2a18af4"
	poolID       = "9dcf590a-1192-4a9c-b3e4-e0902974c2c0"
	otherPoolID  = "0b9e2a5c-6f0d-4a0e-8d38-3f4c6b0d1e2f"
	instanceJWT  = "super-secret-instance-jwt"
)

const baseConfig = `
[proxmox]
api_url = "https://pve1.example.lan:8006"
token_id = "garm@pve!provider"
token_secret = "11111111-2222-3333-4444-555555555555"

[vm]
template = "garm-debian-13"
vmid_min = 7000
vmid_max = 7099
pool = "garm-runners"
bridge = "vmbr0"

[flavors.small]
cores = 2
memory_mb = 4096
disk_gb = 20
`

type env struct {
	srv *pvefake.Server
	api *pve.Client
	cfg *config.Config
}

func newEnv(t *testing.T, extraConfig string, nodes ...string) *env {
	t.Helper()
	if len(nodes) == 0 {
		nodes = []string{"pve1"}
	}
	pve.TaskPollInterval = 5 * time.Millisecond
	srv := pvefake.New(tokenID, tokenSecret, nodes...)
	t.Cleanup(srv.Close)

	cfg, err := config.Parse([]byte(baseConfig + extraConfig))
	if err != nil {
		t.Fatal(err)
	}
	api, err := pve.New(pve.Options{
		URL: srv.APIURL(), TokenID: tokenID, TokenSecret: tokenSecret,
		HTTPClient: srv.Client(), Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}

	srv.AddVM(pvefake.VM{VMID: 9000, Node: "pve1", Template: true, Config: map[string]string{
		"name":  "garm-debian-13",
		"scsi0": "VM-Thin:base-9000-disk-0,size=3G",
		"ide2":  "VM-Thin:vm-9000-cloudinit,media=cdrom",
		"net0":  "virtio=BC:24:11:AA:BB:CC,bridge=vmbr1,firewall=1,tag=30",
		"boot":  "order=scsi0;ide2;net0",
		"tags":  "garm-template",
		"cores": "1",
	}})
	// VMs that must never be touched.
	srv.AddVM(pvefake.VM{VMID: 1003, Node: "pve1", Status: "running", Config: map[string]string{"name": "nas"}})
	srv.AddVM(pvefake.VM{VMID: 8000, Node: "pve1", Config: map[string]string{
		"name": "outside", "tags": "garm;garm-ctrl-" + controllerID,
	}})
	srv.AddVM(pvefake.VM{VMID: 7050, Node: "pve1", Status: "running", Config: map[string]string{"name": "someone"}})
	srv.AddVM(pvefake.VM{VMID: 7051, Node: "pve1", Config: map[string]string{
		"name": "other-garm", "tags": "garm;garm-ctrl-aaaaaaaa-0000-0000-0000-000000000000",
	}})
	return &env{srv: srv, api: api, cfg: cfg}
}

func (e *env) provider(t *testing.T, snippets SnippetStore) *Provider {
	t.Helper()
	p, err := New(Options{Config: e.cfg, ControllerID: controllerID, API: e.api, Snippets: snippets})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func bootstrap(name string) commonParams.BootstrapInstance {
	return commonParams.BootstrapInstance{
		Name: name,
		Tools: []commonParams.RunnerApplicationDownload{{
			OS:           ptr("linux"),
			Architecture: ptr("x64"),
			DownloadURL:  ptr("https://github.com/actions/runner/releases/download/v2.330.0/actions-runner-linux-x64-2.330.0.tar.gz"),
			Filename:     ptr("actions-runner-linux-x64-2.330.0.tar.gz"),
		}},
		RepoURL:       "https://github.com/example/repo",
		CallbackURL:   "https://garm.example.lan/api/v1/callbacks",
		MetadataURL:   "https://garm.example.lan/api/v1/metadata",
		InstanceToken: instanceJWT,
		OSType:        commonParams.Linux,
		OSArch:        commonParams.Amd64,
		Flavor:        "small",
		Image:         "garm-debian-13",
		PoolID:        poolID,
		ExtraSpecs:    json.RawMessage(`{}`),
	}
}

func ptr[T any](v T) *T { return &v }

// ourVMs returns the VMIDs of the VMs named like name.
func (e *env) vmNamed(name string) (pvefake.VM, bool) {
	for _, id := range e.srv.VMIDs() {
		vm, _ := e.srv.GetVM(id)
		if vm.Config["name"] == name {
			return vm, true
		}
	}
	return pvefake.VM{}, false
}

// assertUntouched checks that the VMs created by newEnv still exist
// unchanged.
func (e *env) assertUntouched(t *testing.T) {
	t.Helper()
	for id, status := range map[int]string{1003: "running", 8000: "stopped", 7050: "running", 7051: "stopped", 9000: "stopped"} {
		vm, ok := e.srv.GetVM(id)
		if !ok {
			t.Errorf("VM %d was deleted", id)
			continue
		}
		if vm.Status != status {
			t.Errorf("VM %d status changed to %s", id, vm.Status)
		}
	}
	if tmpl, _ := e.srv.GetVM(9000); tmpl.Config["tags"] != "garm-template" || tmpl.Config["cores"] != "1" {
		t.Errorf("the template was modified: %v", tmpl.Config)
	}
}

func TestCreateInstanceISO(t *testing.T) {
	e := newEnv(t, "")
	p := e.provider(t, nil)
	ctx := context.Background()

	inst, err := p.CreateInstance(ctx, bootstrap("garm-abc123"))
	if err != nil {
		t.Fatal(err)
	}
	if inst.Status != commonParams.InstanceRunning || inst.ProviderID != "garm-abc123" || inst.Name != "garm-abc123" {
		t.Fatalf("unexpected instance: %+v (fault %s)", inst, inst.ProviderFault)
	}

	vm, ok := e.vmNamed("garm-abc123")
	if !ok {
		t.Fatal("VM not created")
	}
	if !e.cfg.InRange(vm.VMID) {
		t.Fatalf("VMID %d outside the range", vm.VMID)
	}
	want := map[string]string{
		"tags":   "garm;garm-ctrl-" + controllerID + ";garm-pool-" + poolID,
		"cores":  "2",
		"memory": "4096",
		"net0":   "virtio=BC:24:11:AA:BB:CC,bridge=vmbr0,firewall=1",
		"ide2":   "local:iso/garm-abc123-cidata.iso,media=cdrom",
		"scsi0":  fmt.Sprintf("VM-Thin:base-9000-disk-0/vm-%d-disk-0,size=20G", vm.VMID),
	}
	for k, v := range want {
		if vm.Config[k] != v {
			t.Errorf("config %s = %q, want %q", k, vm.Config[k], v)
		}
	}
	if vm.Status != "running" || vm.Pool != "garm-runners" {
		t.Errorf("status %s, pool %q", vm.Status, vm.Pool)
	}
	if !strings.Contains(vm.Config["description"], "garm-controller-id: "+controllerID) {
		t.Errorf("description lacks the controller marker: %q", vm.Config["description"])
	}

	iso, ok := e.srv.Volume("local:iso/garm-abc123-cidata.iso")
	if !ok {
		t.Fatal("ISO not uploaded")
	}
	ud, err := cloudinit.ReadISOFile(iso, "user-data")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(ud), "#cloud-config") || !strings.Contains(string(ud), "install_runner.sh") {
		t.Errorf("unexpected user-data:\n%s", ud)
	}
	md, _ := cloudinit.ReadISOFile(iso, "meta-data")
	if !strings.Contains(string(md), "local-hostname: garm-abc123") {
		t.Errorf("unexpected meta-data: %s", md)
	}

	got, err := p.GetInstance(ctx, "garm-abc123")
	if err != nil || got.Status != commonParams.InstanceRunning {
		t.Fatalf("GetInstance() = %+v, %v", got, err)
	}
	e.srv.SetVM(vm.VMID, func(v *pvefake.VM) { v.AgentAddresses = []string{"10.0.0.42"} })
	got, _ = p.GetInstance(ctx, "garm-abc123")
	if len(got.Addresses) != 1 || got.Addresses[0].Address != "10.0.0.42" {
		t.Errorf("addresses = %+v", got.Addresses)
	}

	list, err := p.ListInstances(ctx, poolID)
	if err != nil || len(list) != 1 || list[0].Name != "garm-abc123" {
		t.Fatalf("ListInstances(pool) = %+v, %v", list, err)
	}
	if list, _ := p.ListInstances(ctx, otherPoolID); len(list) != 0 {
		t.Fatalf("ListInstances(other pool) = %+v", list)
	}

	if err := p.DeleteInstance(ctx, "garm-abc123"); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.vmNamed("garm-abc123"); ok {
		t.Fatal("VM not deleted")
	}
	if vols := e.srv.Volumes(); len(vols) != 0 {
		t.Fatalf("volumes left behind: %v", vols)
	}
	if err := p.DeleteInstance(ctx, "garm-abc123"); err != nil {
		t.Fatalf("deleting a missing instance must be a no-op: %v", err)
	}
	if _, err := p.GetInstance(ctx, "garm-abc123"); !errors.Is(err, commonErrors.ErrNotFound) {
		t.Fatalf("GetInstance(deleted) = %v, want not found", err)
	}
	e.assertUntouched(t)
}

func TestCreateInstanceRetriesOnVMIDConflict(t *testing.T) {
	e := newEnv(t, "")
	var tried []int
	e.srv.CloneHook = func(_, newID int) (string, string) {
		tried = append(tried, newID)
		if len(tried) <= 2 {
			// Another provider process took the VMID between the check and
			// the clone.
			return fmt.Sprintf("VM %d already exists", newID), ""
		}
		return "", ""
	}
	p := e.provider(t, nil)
	inst, _ := p.CreateInstance(context.Background(), bootstrap("garm-conflict"))
	if inst.Status != commonParams.InstanceRunning {
		t.Fatalf("status %s, fault %s", inst.Status, inst.ProviderFault)
	}
	if len(tried) != 3 {
		t.Fatalf("clone attempts = %v, want 3", tried)
	}
	vm, _ := e.vmNamed("garm-conflict")
	if vm.VMID != tried[2] {
		t.Fatalf("VM created with VMID %d, want %d", vm.VMID, tried[2])
	}
}

func TestCreateInstanceFallsBackToFullClone(t *testing.T) {
	e := newEnv(t, "")
	// The template is on LVM, which cannot hold linked clones, but the
	// configuration still asks for them.
	e.srv.AddStorage(pvefake.Storage{ID: "VM-Thin", Type: "lvm", Content: []string{"images"}})
	p := e.provider(t, nil)

	inst, err := p.CreateInstance(context.Background(), bootstrap("garm-lvm"))
	if err != nil {
		t.Fatal(err)
	}
	if inst.Status != commonParams.InstanceRunning {
		t.Fatalf("status = %s, fault %s", inst.Status, inst.ProviderFault)
	}
	vm, ok := e.vmNamed("garm-lvm")
	if !ok {
		t.Fatal("VM not created")
	}
	if want := fmt.Sprintf("VM-Thin:vm-%d-disk-0,size=20G", vm.VMID); vm.Config["scsi0"] != want {
		t.Fatalf("scsi0 = %q, want a full copy %q", vm.Config["scsi0"], want)
	}
}

func TestCreateInstanceSkipsHiddenVMIDs(t *testing.T) {
	e := newEnv(t, "")
	e.cfg.VM.VMIDMin, e.cfg.VM.VMIDMax = 7000, 7002
	e.srv.AddVM(pvefake.VM{VMID: 7000, Node: "pve1", Hidden: true})
	e.srv.AddVM(pvefake.VM{VMID: 7001, Node: "pve1", Hidden: true})
	p := e.provider(t, nil)
	inst, _ := p.CreateInstance(context.Background(), bootstrap("garm-hidden"))
	if inst.Status != commonParams.InstanceRunning {
		t.Fatalf("status %s, fault %s", inst.Status, inst.ProviderFault)
	}
	if vm, _ := e.vmNamed("garm-hidden"); vm.VMID != 7002 {
		t.Fatalf("VMID = %d, want 7002", vm.VMID)
	}
}

func TestCreateInstanceRangeFull(t *testing.T) {
	e := newEnv(t, "")
	e.cfg.VM.VMIDMin, e.cfg.VM.VMIDMax = 7050, 7051 // both used
	p := e.provider(t, nil)
	before := e.srv.VMIDs()
	inst, err := p.CreateInstance(context.Background(), bootstrap("garm-full"))
	if err != nil {
		t.Fatal(err)
	}
	if inst.Status != commonParams.InstanceError || inst.ProviderID != "garm-full" {
		t.Fatalf("unexpected instance %+v", inst)
	}
	if !strings.Contains(string(inst.ProviderFault), "no free VMID in the range 7050-7051") {
		t.Fatalf("fault = %s", inst.ProviderFault)
	}
	if !slices.Equal(before, e.srv.VMIDs()) {
		t.Fatalf("VMs changed: %v -> %v", before, e.srv.VMIDs())
	}
	e.assertUntouched(t)
}

func TestCreateInstanceStartFailureCleansUp(t *testing.T) {
	e := newEnv(t, "")
	e.srv.StartHook = func(int) string { return "start failed: not enough memory" }
	p := e.provider(t, nil)
	inst, err := p.CreateInstance(context.Background(), bootstrap("garm-nomem"))
	if err != nil {
		t.Fatal(err)
	}
	if inst.Status != commonParams.InstanceError || !strings.Contains(string(inst.ProviderFault), "not enough memory") {
		t.Fatalf("instance %+v, fault %s", inst, inst.ProviderFault)
	}
	if strings.Contains(string(inst.ProviderFault), instanceJWT) {
		t.Fatal("the provider fault leaks the instance token")
	}
	if _, ok := e.vmNamed("garm-nomem"); ok {
		t.Fatal("the failed VM was not removed")
	}
	if vols := e.srv.Volumes(); len(vols) != 0 {
		t.Fatalf("volumes left behind: %v", vols)
	}
	e.assertUntouched(t)
}

func TestCreateInstanceUploadFailureCleansUp(t *testing.T) {
	e := newEnv(t, "")
	e.srv.UploadHook = func(string) string { return "storage 'local' does not support content-type 'iso'" }
	p := e.provider(t, nil)
	inst, _ := p.CreateInstance(context.Background(), bootstrap("garm-noiso"))
	if inst.Status != commonParams.InstanceError || !strings.Contains(string(inst.ProviderFault), "accept ISO images") {
		t.Fatalf("instance %+v, fault %s", inst, inst.ProviderFault)
	}
	if _, ok := e.vmNamed("garm-noiso"); ok {
		t.Fatal("the failed VM was not removed")
	}
}

func TestCreateInstanceErrors(t *testing.T) {
	cases := map[string]struct {
		mutate func(*commonParams.BootstrapInstance)
		fault  string
	}{
		"missing template": {func(b *commonParams.BootstrapInstance) { b.Image = "nope" }, `template "nope" not found`},
		"not a template":   {func(b *commonParams.BootstrapInstance) { b.Image = "7050" }, "is not a template"},
		"unknown flavor":   {func(b *commonParams.BootstrapInstance) { b.Flavor = "huge" }, `unknown flavor "huge"`},
		"windows":          {func(b *commonParams.BootstrapInstance) { b.OSType = commonParams.Windows }, "only linux"},
		"bad name":         {func(b *commonParams.BootstrapInstance) { b.Name = "bad_name!" }, "not a valid VM name"},
		"bad extra specs":  {func(b *commonParams.BootstrapInstance) { b.ExtraSpecs = json.RawMessage(`{"cores": 0}`) }, "cores must be at least 1"},
		"duplicate name":   {func(b *commonParams.BootstrapInstance) { b.Name = "someone" }, "already exists"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, "")
			p := e.provider(t, nil)
			b := bootstrap("garm-err")
			tc.mutate(&b)
			before := e.srv.VMIDs()
			inst, err := p.CreateInstance(context.Background(), b)
			if err != nil {
				t.Fatal(err)
			}
			if inst.Status != commonParams.InstanceError || !strings.Contains(string(inst.ProviderFault), tc.fault) {
				t.Fatalf("status %s, fault %q, want %q", inst.Status, inst.ProviderFault, tc.fault)
			}
			if !slices.Equal(before, e.srv.VMIDs()) {
				t.Fatalf("VMs changed: %v -> %v", before, e.srv.VMIDs())
			}
			e.assertUntouched(t)
		})
	}
}

func TestDefaultImageAndFlavor(t *testing.T) {
	e := newEnv(t, "")
	p := e.provider(t, nil)
	b := bootstrap("garm-default")
	b.Image, b.Flavor = "default", "default"
	inst, _ := p.CreateInstance(context.Background(), b)
	if inst.Status != commonParams.InstanceRunning {
		t.Fatalf("fault %s", inst.ProviderFault)
	}
	vm, _ := e.vmNamed("garm-default")
	if vm.Config["cores"] != "1" || !strings.HasSuffix(vm.Config["scsi0"], "size=3G") {
		t.Fatalf("the default flavor must keep the template hardware: %v", vm.Config)
	}
}

func TestTemplateByVMIDAndExtraSpecs(t *testing.T) {
	e := newEnv(t, "")
	p := e.provider(t, nil)
	b := bootstrap("garm-specs")
	b.Image = "9000"
	b.ExtraSpecs = json.RawMessage(`{"cores": 4, "memory_mb": 8192, "vlan": 42, "extra_packages": ["jq"], "runner_install_template": null}`)
	inst, _ := p.CreateInstance(context.Background(), b)
	if inst.Status != commonParams.InstanceRunning {
		t.Fatalf("fault %s", inst.ProviderFault)
	}
	vm, _ := e.vmNamed("garm-specs")
	if vm.Config["cores"] != "4" || vm.Config["memory"] != "8192" || !strings.Contains(vm.Config["net0"], "tag=42") {
		t.Fatalf("extra specs not applied: %v", vm.Config)
	}
	iso, _ := e.srv.Volume("local:iso/garm-specs-cidata.iso")
	ud, _ := cloudinit.ReadISOFile(iso, "user-data")
	if !strings.Contains(string(ud), "- jq") {
		t.Fatalf("extra package missing from user-data:\n%s", ud)
	}
}

func TestOwnershipRules(t *testing.T) {
	e := newEnv(t, "")
	p := e.provider(t, nil)
	ctx := context.Background()
	// Untagged VM in range, VM of another controller, our tag outside the
	// range: none may be touched.
	for _, name := range []string{"someone", "other-garm", "outside", "nas"} {
		if err := p.DeleteInstance(ctx, name); err != nil {
			t.Fatalf("DeleteInstance(%s): %v", name, err)
		}
		if err := p.Stop(ctx, name, true); !errors.Is(err, commonErrors.ErrNotFound) {
			t.Fatalf("Stop(%s) = %v, want not found", name, err)
		}
		if _, err := p.GetInstance(ctx, name); !errors.Is(err, commonErrors.ErrNotFound) {
			t.Fatalf("GetInstance(%s) = %v, want not found", name, err)
		}
	}
	if err := p.RemoveAllInstances(ctx); err != nil {
		t.Fatal(err)
	}
	if list, _ := p.ListInstances(ctx, ""); len(list) != 0 {
		t.Fatalf("ListInstances() = %+v", list)
	}
	e.assertUntouched(t)
}

func TestDeleteUntaggedLeftover(t *testing.T) {
	e := newEnv(t, "")
	p := e.provider(t, nil)
	// A creation killed right after the clone: no tags, but the clone call
	// wrote the controller ID in the description.
	e.srv.AddVM(pvefake.VM{VMID: 7010, Node: "pve1", Config: map[string]string{
		"name": "garm-killed", "tags": "garm-template", "description": p.description(poolID),
	}})
	e.srv.AddVolume("local:iso/garm-killed-cidata.iso", []byte("iso"))
	if err := p.DeleteInstance(context.Background(), "garm-killed"); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.srv.GetVM(7010); ok {
		t.Fatal("leftover VM not deleted")
	}
	if len(e.srv.Volumes()) != 0 {
		t.Fatalf("leftover ISO not deleted: %v", e.srv.Volumes())
	}
	e.assertUntouched(t)
}

func TestRemoveAllInstances(t *testing.T) {
	e := newEnv(t, "")
	p := e.provider(t, nil)
	ctx := context.Background()
	for _, n := range []string{"garm-a", "garm-b"} {
		b := bootstrap(n)
		if n == "garm-b" {
			b.PoolID = otherPoolID
		}
		if inst, _ := p.CreateInstance(ctx, b); inst.Status != commonParams.InstanceRunning {
			t.Fatalf("fault %s", inst.ProviderFault)
		}
	}
	if list, _ := p.ListInstances(ctx, otherPoolID); len(list) != 1 {
		t.Fatalf("ListInstances(other) = %v", list)
	}
	if err := p.RemoveAllInstances(ctx); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"garm-a", "garm-b"} {
		if _, ok := e.vmNamed(n); ok {
			t.Fatalf("%s not deleted", n)
		}
	}
	e.assertUntouched(t)
}

func TestStartStop(t *testing.T) {
	e := newEnv(t, "")
	p := e.provider(t, nil)
	ctx := context.Background()
	if _, err := p.CreateInstance(ctx, bootstrap("garm-ss")); err != nil {
		t.Fatal(err)
	}
	if err := p.Stop(ctx, "garm-ss", false); err != nil {
		t.Fatal(err)
	}
	if got, _ := p.GetInstance(ctx, "garm-ss"); got.Status != commonParams.InstanceStopped {
		t.Fatalf("status %s after Stop", got.Status)
	}
	if err := p.Start(ctx, "garm-ss"); err != nil {
		t.Fatal(err)
	}
	if got, _ := p.GetInstance(ctx, "garm-ss"); got.Status != commonParams.InstanceRunning {
		t.Fatalf("status %s after Start", got.Status)
	}
	// A running VM can be deleted: it is stopped first.
	if err := p.DeleteInstance(ctx, "garm-ss"); err != nil {
		t.Fatal(err)
	}
}

// The cluster listing shows the status published by pvestatd, which can be
// 10 seconds old. Start and Stop must not trust it.
func TestStartStopWithStaleListing(t *testing.T) {
	e := newEnv(t, "")
	p := e.provider(t, nil)
	ctx := context.Background()
	if inst, _ := p.CreateInstance(ctx, bootstrap("garm-stale")); inst.Status != commonParams.InstanceRunning {
		t.Fatalf("CreateInstance: %+v (%s)", inst, inst.ProviderFault)
	}
	vmid := e.vmidOf(t, "garm-stale")
	e.srv.PublishStats() // the listing says "running" from now on

	if err := p.Stop(ctx, "garm-stale", true); err != nil {
		t.Fatal(err)
	}
	if vm, _ := e.srv.GetVM(vmid); vm.Status != "stopped" {
		t.Fatalf("status %s after Stop", vm.Status)
	}
	if got, _ := p.GetInstance(ctx, "garm-stale"); got.Status != commonParams.InstanceStopped {
		t.Fatalf("GetInstance reports %s after Stop", got.Status)
	}
	if err := p.Start(ctx, "garm-stale"); err != nil {
		t.Fatal(err)
	}
	if vm, _ := e.srv.GetVM(vmid); vm.Status != "running" {
		t.Fatalf("Start trusted the stale listing: status %s", vm.Status)
	}
}

// A VM is found by name as soon as it exists, before pvestatd publishes it.
func TestDeleteRightAfterCreate(t *testing.T) {
	e := newEnv(t, "")
	p := e.provider(t, nil)
	ctx := context.Background()
	if _, err := p.CreateInstance(ctx, bootstrap("garm-quick")); err != nil {
		t.Fatal(err)
	}
	if err := p.DeleteInstance(ctx, "garm-quick"); err != nil {
		t.Fatal(err)
	}
	for _, id := range e.srv.VMIDs() {
		if vm, _ := e.srv.GetVM(id); vm.Config["name"] == "garm-quick" {
			t.Fatalf("VM %d was left behind", id)
		}
	}
}

// vmReadAPI replaces the VM call of the Proxmox API.
type vmReadAPI struct {
	API
	vm func(ctx context.Context, node string, vmid int) (*pve.VM, error)
}

func (a vmReadAPI) VM(ctx context.Context, node string, vmid int) (*pve.VM, error) {
	return a.vm(ctx, node, vmid)
}

// addRunner adds a running VM that this controller owns.
func (e *env) addRunner(p *Provider, vmid int, name string) {
	e.srv.AddVM(pvefake.VM{VMID: vmid, Node: "pve1", Status: "running", Config: map[string]string{
		"name": name, "tags": TagManaged + ";" + p.controllerTag(), "description": p.description(poolID),
	}})
}

// The guest list of Proxmox can be seconds old: it can show a VMID under the
// name of a deleted runner after a new runner took it.
func TestDeleteKeepsNewRunnerWithReusedVMID(t *testing.T) {
	e := newEnv(t, "")
	p := e.provider(t, nil)
	e.addRunner(p, 7010, "garm-old")
	e.srv.SetVM(7010, func(vm *pvefake.VM) { vm.Config["name"] = "garm-new" })

	if err := p.DeleteInstance(context.Background(), "garm-old"); err != nil {
		t.Fatal(err)
	}
	if vm, ok := e.srv.GetVM(7010); !ok || vm.Status != "running" {
		t.Fatalf("the new runner was stopped or deleted: found %t, status %q", ok, vm.Status)
	}
}

// Another delete of the same runner can finish while this one stops the VM.
func TestDeleteKeepsRunnerThatTookVMIDDuringStop(t *testing.T) {
	e := newEnv(t, "")
	p := e.provider(t, nil)
	e.addRunner(p, 7010, "garm-old")
	reads := 0
	p.api = vmReadAPI{API: e.api, vm: func(ctx context.Context, node string, vmid int) (*pve.VM, error) {
		if reads++; reads == 2 {
			e.srv.SetVM(vmid, func(vm *pvefake.VM) { vm.Config["name"] = "garm-new" })
		}
		return e.api.VM(ctx, node, vmid)
	}}

	if err := p.DeleteInstance(context.Background(), "garm-old"); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.srv.GetVM(7010); !ok {
		t.Fatal("the new runner was deleted")
	}
}

func TestDeleteFailsWhenVMCannotBeRead(t *testing.T) {
	e := newEnv(t, "")
	p := e.provider(t, nil)
	e.addRunner(p, 7010, "garm-old")
	errRead := errors.New("read failed")
	p.api = vmReadAPI{API: e.api, vm: func(context.Context, string, int) (*pve.VM, error) { return nil, errRead }}

	if err := p.DeleteInstance(context.Background(), "garm-old"); !errors.Is(err, errRead) {
		t.Fatalf("error = %v, want %v", err, errRead)
	}
	if vm, ok := e.srv.GetVM(7010); !ok || vm.Status != "running" {
		t.Fatalf("a VM that cannot be read was touched: found %t, status %q", ok, vm.Status)
	}
}

type memSnippets struct {
	mu    sync.Mutex
	files map[string][]byte // node/name -> data
}

func (m *memSnippets) Write(_ context.Context, node, name string, data []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.files[node+"/"+name] = data
	return nil
}

func (m *memSnippets) Remove(_ context.Context, node string, names ...string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, n := range names {
		delete(m.files, node+"/"+n)
	}
	return nil
}

func TestSnippetMethod(t *testing.T) {
	e := newEnv(t, `
[cloud_init]
method = "snippet"
[cloud_init.ssh]
private_key_file = "/etc/garm/id_ed25519"
known_hosts_file = "/etc/garm/known_hosts"
`)
	store := &memSnippets{files: map[string][]byte{}}
	p := e.provider(t, store)
	ctx := context.Background()
	inst, _ := p.CreateInstance(ctx, bootstrap("garm-snip"))
	if inst.Status != commonParams.InstanceRunning {
		t.Fatalf("fault %s", inst.ProviderFault)
	}
	vm, _ := e.vmNamed("garm-snip")
	want := "user=local:snippets/garm-snip-user-data.yaml,meta=local:snippets/garm-snip-meta-data.yaml"
	if vm.Config["cicustom"] != want {
		t.Fatalf("cicustom = %q", vm.Config["cicustom"])
	}
	if vm.Config["ipconfig0"] != "ip=dhcp" {
		t.Fatalf("ipconfig0 = %q", vm.Config["ipconfig0"])
	}
	if !strings.Contains(vm.Config["ide2"], "cloudinit") {
		t.Fatalf("the cloud-init drive was removed: %q", vm.Config["ide2"])
	}
	ud := store.files["pve1/garm-snip-user-data.yaml"]
	if !strings.HasPrefix(string(ud), "#cloud-config") {
		t.Fatalf("user-data snippet = %q", ud)
	}
	if len(e.srv.Volumes()) != 0 {
		t.Fatalf("the snippet method must not upload ISOs: %v", e.srv.Volumes())
	}
	if err := p.DeleteInstance(ctx, "garm-snip"); err != nil {
		t.Fatal(err)
	}
	if len(store.files) != 0 {
		t.Fatalf("snippets left behind: %v", slices.Collect(maps.Keys(store.files)))
	}
}

func TestSnippetMethodAddsCloudInitDrive(t *testing.T) {
	e := newEnv(t, `
[cloud_init]
method = "snippet"
[cloud_init.ssh]
private_key_file = "/k"
known_hosts_file = "/h"
`)
	e.srv.SetVM(9000, func(vm *pvefake.VM) { vm.Config["ide2"] = "none,media=cdrom" })
	p := e.provider(t, &memSnippets{files: map[string][]byte{}})
	if inst, _ := p.CreateInstance(context.Background(), bootstrap("garm-nodrive")); inst.Status != commonParams.InstanceRunning {
		t.Fatalf("fault %s", inst.ProviderFault)
	}
	vm, _ := e.vmNamed("garm-nodrive")
	if vm.Config["ide3"] != "VM-Thin:cloudinit" {
		t.Fatalf("cloud-init drive not added: %v", vm.Config)
	}
	e.srv.SetVM(9000, func(vm *pvefake.VM) { vm.Config["ide2"] = "VM-Thin:vm-9000-cloudinit,media=cdrom" })
}

func TestPlacement(t *testing.T) {
	t.Run("template node only", func(t *testing.T) {
		e := newEnv(t, "", "pve1", "pve2")
		e.srv.AddNode(pvefake.Node{Name: "pve2", Online: true, Mem: 0, MaxMem: 1 << 40})
		p := e.provider(t, nil)
		if _, err := p.CreateInstance(context.Background(), bootstrap("garm-p1")); err != nil {
			t.Fatal(err)
		}
		if vm, _ := e.vmNamed("garm-p1"); vm.Node != "pve1" {
			t.Fatalf("node = %s, want pve1 (the only node with the template)", vm.Node)
		}
	})
	t.Run("node not allowed", func(t *testing.T) {
		e := newEnv(t, "", "pve1", "pve2")
		e.cfg.VM.Nodes = []string{"pve2"}
		p := e.provider(t, nil)
		inst, _ := p.CreateInstance(context.Background(), bootstrap("garm-p2"))
		if inst.Status != commonParams.InstanceError || !strings.Contains(string(inst.ProviderFault), "no allowed online node") {
			t.Fatalf("fault %s", inst.ProviderFault)
		}
	})
	t.Run("cross node clone", func(t *testing.T) {
		e := newEnv(t, "", "pve1", "pve2")
		e.cfg.VM.Nodes = []string{"pve2"}
		e.cfg.VM.CrossNodeClone = true
		p := e.provider(t, nil)
		inst, _ := p.CreateInstance(context.Background(), bootstrap("garm-p3"))
		if inst.Status != commonParams.InstanceRunning {
			t.Fatalf("fault %s", inst.ProviderFault)
		}
		if vm, _ := e.vmNamed("garm-p3"); vm.Node != "pve2" {
			t.Fatalf("node = %s, want pve2", vm.Node)
		}
	})
	t.Run("same template name on each node", func(t *testing.T) {
		e := newEnv(t, "", "pve1", "pve2")
		e.srv.AddNode(pvefake.Node{Name: "pve2", Online: true, Mem: 0, MaxMem: 1 << 40})
		tmpl, _ := e.srv.GetVM(9000)
		tmpl.VMID, tmpl.Node = 9001, "pve2"
		e.srv.AddVM(tmpl)
		p := e.provider(t, nil)
		if _, err := p.CreateInstance(context.Background(), bootstrap("garm-p4")); err != nil {
			t.Fatal(err)
		}
		if vm, _ := e.vmNamed("garm-p4"); vm.Node != "pve2" {
			t.Fatalf("node = %s, want pve2 (most free memory)", vm.Node)
		}
	})
}

// TestConcurrentCreates simulates GARM running several provider processes
// at the same time for the same pool.
func TestConcurrentCreates(t *testing.T) {
	e := newEnv(t, "")
	e.cfg.VM.VMIDMin, e.cfg.VM.VMIDMax = 7000, 7014 // 7050/7051 are outside
	const n = 12
	var wg sync.WaitGroup
	results := make([]commonParams.ProviderInstance, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := e.provider(t, nil) // one provider per "process"
			results[i], _ = p.CreateInstance(context.Background(), bootstrap(fmt.Sprintf("garm-c%02d", i)))
		}()
	}
	wg.Wait()
	seen := map[int]bool{}
	for i, r := range results {
		if r.Status != commonParams.InstanceRunning {
			t.Fatalf("instance %d: fault %s", i, r.ProviderFault)
		}
		vm, ok := e.vmNamed(r.Name)
		if !ok || seen[vm.VMID] || !e.cfg.InRange(vm.VMID) {
			t.Fatalf("instance %s: VMID %d (ok=%v)", r.Name, vm.VMID, ok)
		}
		seen[vm.VMID] = true
	}
	e.assertUntouched(t)
}

func TestValidatePoolInfoAndSchemas(t *testing.T) {
	e := newEnv(t, "")
	p := e.provider(t, nil)
	ctx := context.Background()
	specs := base64.StdEncoding.EncodeToString([]byte(`{"cores": 2, "disable_updates": true}`))
	if err := p.ValidatePoolInfo(ctx, "garm-debian-13", "small", "", specs); err != nil {
		t.Fatal(err)
	}
	if err := p.ValidatePoolInfo(ctx, "x", "huge", "", ""); err == nil {
		t.Fatal("unknown flavor must fail")
	}
	bad := base64.StdEncoding.EncodeToString([]byte(`{"vlan": 5000}`))
	if err := p.ValidatePoolInfo(ctx, "x", "small", "", bad); err == nil {
		t.Fatal("invalid VLAN must fail")
	}
	for _, f := range []func(context.Context) (string, error){p.GetConfigJSONSchema, p.GetExtraSpecsJSONSchema} {
		s, err := f(ctx)
		if err != nil || !json.Valid([]byte(s)) || !strings.Contains(s, "properties") {
			t.Fatalf("schema = %s, %v", s, err)
		}
	}
	if v := p.GetSupportedInterfaceVersions(ctx); !slices.Equal(v, []string{"v0.1.0", "v0.1.1"}) {
		t.Fatalf("interface versions = %v", v)
	}
}

func TestNewRequiresControllerID(t *testing.T) {
	e := newEnv(t, "")
	if _, err := New(Options{Config: e.cfg, API: e.api}); err == nil {
		t.Fatal("want an error")
	}
}

// vmidOf returns the VMID of the VM named name in the fake server.
func (e *env) vmidOf(t *testing.T, name string) int {
	t.Helper()
	for _, id := range e.srv.VMIDs() {
		if vm, _ := e.srv.GetVM(id); vm.Config["name"] == name {
			return id
		}
	}
	t.Fatalf("no VM named %s", name)
	return 0
}

// The runner keeps the PATH of its install script for every job: the user
// data must put ~/.local/bin and ~/.cargo/bin in it first, as on
// GitHub-hosted runners, and keep the pre-install scripts of the pool.
func TestUserDataRunnerPath(t *testing.T) {
	e := newEnv(t, "")
	p := e.provider(t, nil)
	b := bootstrap("garm-path")
	mine := base64.StdEncoding.EncodeToString([]byte("#!/bin/sh\necho mine\n"))
	b.ExtraSpecs = json.RawMessage(`{"pre_install_scripts": {"10-mine": "` + mine + `"}}`)
	if inst, _ := p.CreateInstance(context.Background(), b); inst.Status != commonParams.InstanceRunning {
		t.Fatalf("fault %s", inst.ProviderFault)
	}
	iso, _ := e.srv.Volume("local:iso/garm-path-cidata.iso")
	raw, _ := cloudinit.ReadISOFile(iso, "user-data")
	ud := string(raw)
	order := []string{"/garm-pre-install/" + runnerPathScriptName, "/garm-pre-install/10-mine", "su -l -c /install_runner.sh"}
	last := -1
	for _, s := range order {
		i := strings.LastIndex(ud, "- "+s)
		if i < 0 || i < last {
			t.Fatalf("runcmd lacks %q or runs it out of order:\n%s", s, ud)
		}
		last = i
	}
	for _, s := range []string{base64.StdEncoding.EncodeToString([]byte(runnerPathScript)), mine} {
		if !strings.Contains(ud, s) {
			t.Fatalf("user-data lacks a pre-install script:\n%s", ud)
		}
	}

	// Run the script, writing the profile file elsewhere, then source that
	// file as a login shell of the runner would.
	dir := t.TempDir()
	profile := filepath.Join(dir, "garm-runner-path.sh")
	script := strings.ReplaceAll(runnerPathScript, runnerPathProfile, profile)
	if out, err := exec.Command("sh", "-c", script).CombinedOutput(); err != nil {
		t.Fatalf("script: %v\n%s", err, out)
	}
	for _, c := range []struct{ before, want string }{
		// The PATH that Debian gives a user.
		{"/usr/local/bin:/usr/bin:/bin:/usr/games", "/home/runner/.local/bin:/home/runner/.cargo/bin:/usr/local/bin:/usr/bin:/bin:/usr/games:/usr/local/sbin:/usr/sbin:/sbin"},
		// sbin folders already there are not added twice.
		{"/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "/home/runner/.local/bin:/home/runner/.cargo/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"},
	} {
		out, err := exec.Command("sh", "-c", `HOME=/home/runner; PATH="$2"; . "$1"; echo "$PATH"; echo "d=${d:-unset}"`, "sh", profile, c.before).Output()
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(string(out)); got != c.want+"\nd=unset" {
			t.Fatalf("PATH %q became %q", c.before, got)
		}
	}
}

// While init rebuilds a template, a VM that is not a template yet may have
// the template name: the provider clones the template that has it.
func TestTemplateNameShared(t *testing.T) {
	e := newEnv(t, "")
	e.srv.AddVM(pvefake.VM{VMID: 7090, Node: "pve1", Status: "stopped", Config: map[string]string{"name": "garm-debian-13"}})
	p := e.provider(t, nil)
	inst, _ := p.CreateInstance(context.Background(), bootstrap("garm-shared"))
	if inst.Status != commonParams.InstanceRunning {
		t.Fatalf("fault %s", inst.ProviderFault)
	}
	vm, _ := e.vmNamed("garm-shared")
	if !strings.Contains(vm.Config["scsi0"], "base-9000-disk-0") {
		t.Fatalf("cloned from the wrong VM: %v", vm.Config)
	}
}
