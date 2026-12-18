// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package pve_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Impre-visible/garm-provider-proxmox/internal/pve"
	"github.com/Impre-visible/garm-provider-proxmox/internal/pvefake"
)

const (
	tokenID     = "garm@pve!provider"
	tokenSecret = "00000000-0000-0000-0000-000000000000"
)

func newClient(t *testing.T, srv *pvefake.Server, secret string) *pve.Client {
	t.Helper()
	pve.TaskPollInterval = 10 * time.Millisecond
	c, err := pve.New(pve.Options{
		URL:         srv.APIURL(),
		TokenID:     tokenID,
		TokenSecret: secret,
		HTTPClient:  srv.Client(),
		Timeout:     5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestClientLifecycle(t *testing.T) {
	srv := pvefake.New(tokenID, tokenSecret, "pve1")
	defer srv.Close()
	srv.AddVM(pvefake.VM{VMID: 9000, Node: "pve1", Template: true, Config: map[string]string{
		"name": "garm-debian-13", "scsi0": "VM-Thin:base-9000-disk-0,size=3G", "tags": "template",
	}})
	srv.AddVM(pvefake.VM{VMID: 7005, Node: "pve1", Hidden: true})

	c := newClient(t, srv, tokenSecret)
	ctx := context.Background()

	v, err := c.Version(ctx)
	if err != nil || v != "9.1.2" {
		t.Fatalf("Version() = %q, %v", v, err)
	}

	guests, err := c.Guests(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(guests) != 1 || !guests[0].Template || !guests[0].HasTag("TEMPLATE") {
		t.Fatalf("unexpected guests: %+v", guests)
	}

	if free, err := c.VMIDFree(ctx, 7005); err != nil || free {
		t.Fatalf("VMIDFree(7005) = %v, %v; want false", free, err)
	}
	if free, err := c.VMIDFree(ctx, 7006); err != nil || !free {
		t.Fatalf("VMIDFree(7006) = %v, %v; want true", free, err)
	}

	err = c.Clone(ctx, "pve1", 9000, pve.CloneSpec{NewID: 7005, Name: "x"})
	if !pve.IsVMIDConflict(err) {
		t.Fatalf("clone onto a used VMID: got %v, want a conflict", err)
	}
	if err := c.Clone(ctx, "pve1", 9000, pve.CloneSpec{NewID: 7006, Name: "runner-1", Pool: "garm-runners"}); err != nil {
		t.Fatal(err)
	}
	vm, err := c.VM(ctx, "pve1", 7006)
	if err != nil {
		t.Fatal(err)
	}
	if vm.Config.Name != "runner-1" || vm.Status != "stopped" {
		t.Fatalf("unexpected clone: %+v", vm)
	}
	if got := vm.Config.MergeDisks()["scsi0"]; got != "VM-Thin:base-9000-disk-0/vm-7006-disk-0,size=3G" {
		t.Fatalf("unexpected linked clone disk %q", got)
	}

	if err := c.SetConfig(ctx, "pve1", 7006, map[string]string{"tags": "garm;x"}, []string{"ide2"}); err != nil {
		t.Fatal(err)
	}
	if err := c.ResizeDisk(ctx, "pve1", 7006, "scsi0", "20G"); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(ctx, "pve1", 7006); err != nil {
		t.Fatal(err)
	}
	if _, err := c.GuestAddresses(ctx, "pve1", 7006); err == nil {
		t.Fatal("GuestAddresses without agent: want an error")
	}
	srv.SetVM(7006, func(vm *pvefake.VM) { vm.AgentAddresses = []string{"192.168.1.50", "fe80::1"} })
	addrs, err := c.GuestAddresses(ctx, "pve1", 7006)
	if err != nil || !slices.Equal(addrs, []string{"192.168.1.50"}) {
		t.Fatalf("GuestAddresses() = %v, %v", addrs, err)
	}
	if err := c.Stop(ctx, "pve1", 7006); err != nil {
		t.Fatal(err)
	}

	if err := c.UploadISO(ctx, "pve1", "local", "runner-1-cidata.iso", []byte("iso")); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteVolume(ctx, "pve1", "local", "local:iso/runner-1-cidata.iso"); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteVolume(ctx, "pve1", "local", "local:iso/runner-1-cidata.iso"); !pve.IsNotFound(err) {
		t.Fatalf("deleting a missing volume: got %v, want not found", err)
	}

	if err := c.Delete(ctx, "pve1", 7006); err != nil {
		t.Fatal(err)
	}
	if _, err := c.VM(ctx, "pve1", 7006); !pve.IsNotFound(err) {
		t.Fatalf("reading a deleted VM: got %v, want not found", err)
	}
}

func TestTaskFailure(t *testing.T) {
	srv := pvefake.New(tokenID, tokenSecret, "pve1")
	defer srv.Close()
	srv.AddVM(pvefake.VM{VMID: 7001, Node: "pve1"})
	srv.StartHook = func(int) string { return "start failed: not enough memory" }

	c := newClient(t, srv, tokenSecret)
	err := c.Start(context.Background(), "pve1", 7001)
	if err == nil {
		t.Fatal("want an error")
	}
	if want := "not enough memory"; !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q does not mention %q", err, want)
	}
}

func TestBadToken(t *testing.T) {
	srv := pvefake.New(tokenID, tokenSecret, "pve1")
	defer srv.Close()
	c := newClient(t, srv, "wrong")
	_, err := c.Guests(context.Background())
	if !pve.IsForbidden(err) {
		t.Fatalf("got %v, want a permission error", err)
	}
	if strings.Contains(err.Error(), "wrong") {
		t.Fatalf("the error leaks the token secret: %v", err)
	}
}

func TestSplitTags(t *testing.T) {
	got := pve.SplitTags("a;b, c;;")
	if !slices.Equal(got, []string{"a", "b", "c"}) {
		t.Fatalf("SplitTags() = %v", got)
	}
}

func TestErrorClassifiers(t *testing.T) {
	if pve.IsNotFound(nil) || pve.IsVMIDConflict(nil) || pve.IsForbidden(nil) {
		t.Fatal("nil error must not match")
	}
	if !pve.IsVMIDConflict(errors.New("guest ID 7001 is already in use")) {
		t.Fatal("PVE 9.2 wording must match")
	}
}

// /cluster/resources has no name, status or template flag for a VM created
// since pvestatd's last update (about 10 seconds). Guests reads them from the
// VM instead.
func TestGuestsBeforeStatsArePublished(t *testing.T) {
	srv := pvefake.New(tokenID, tokenSecret, "pve1")
	defer srv.Close()
	srv.AddVM(pvefake.VM{VMID: 9000, Node: "pve1", Template: true, Config: map[string]string{"name": "tmpl"}})
	c := newClient(t, srv, tokenSecret)
	ctx := context.Background()

	if err := c.Clone(ctx, "pve1", 9000, pve.CloneSpec{NewID: 7000, Name: "fresh"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(ctx, "pve1", 7000); err != nil {
		t.Fatal(err)
	}
	fresh := func() pve.Guest {
		t.Helper()
		guests, err := c.Guests(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, g := range guests {
			if g.VMID == 7000 {
				return g
			}
		}
		t.Fatalf("VM 7000 not listed: %+v", guests)
		return pve.Guest{}
	}
	if g := fresh(); g.Name != "fresh" || g.Status != "running" || g.Template {
		t.Fatalf("unexpected guest: %+v", g)
	}

	// The published status lags behind; Status reads the live one.
	srv.PublishStats()
	if err := c.Stop(ctx, "pve1", 7000); err != nil {
		t.Fatal(err)
	}
	if g := fresh(); g.Status != "running" {
		t.Fatalf("the fake should still publish the old status, got %q", g.Status)
	}
	if st, err := c.Status(ctx, "pve1", 7000); err != nil || st != "stopped" {
		t.Fatalf("Status() = %q, %v", st, err)
	}
	if _, err := c.Status(ctx, "pve1", 7999); !pve.IsNotFound(err) {
		t.Fatalf("Status() of a missing VM: %v", err)
	}
}

// init renames its template and converts it just before it ends. Guests
// reads templates tagged garm-template from their config, so a run that
// follows within seconds sees the template, not a stopped "-build" VM.
func TestGuestsSeeFreshTemplates(t *testing.T) {
	srv := pvefake.New(tokenID, tokenSecret, "pve1")
	defer srv.Close()
	srv.AddVM(pvefake.VM{VMID: 7099, Node: "pve1", Config: map[string]string{"name": "garm-debian-13-build", "tags": pve.TemplateTag}})
	srv.AddVM(pvefake.VM{VMID: 7098, Node: "pve1", Config: map[string]string{"name": "other-build"}})
	c := newClient(t, srv, tokenSecret)
	ctx := context.Background()
	srv.PublishStats()
	for _, id := range []int{7099, 7098} {
		if err := c.SetConfig(ctx, "pve1", id, map[string]string{"name": "renamed"}, nil); err != nil {
			t.Fatal(err)
		}
		if err := c.ConvertToTemplate(ctx, "pve1", id); err != nil {
			t.Fatal(err)
		}
	}
	guests, err := c.Guests(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range guests {
		switch g.VMID {
		case 7099:
			if g.Name != "renamed" || !g.Template {
				t.Fatalf("tagged template read from the stale listing: %+v", g)
			}
		case 7098:
			// Untagged VMs keep the listing's values: no extra request.
			if g.Name != "other-build" || g.Template {
				t.Fatalf("untagged VM: %+v", g)
			}
		}
	}
}
