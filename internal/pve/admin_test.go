// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package pve_test

import (
	"context"
	"crypto/sha512"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Impre-visible/garm-provider-proxmox/internal/pve"
	"github.com/Impre-visible/garm-provider-proxmox/internal/pvefake"
)

func TestPasswordLogin(t *testing.T) {
	ctx := context.Background()
	srv := pvefake.New(tokenID, tokenSecret, "pve1")
	defer srv.Close()
	srv.AddPassword("root@pam", "right", false)
	srv.AddPassword("tfa@pam", "right", true)

	login := func(user, password string) (*pve.Client, error) {
		c, err := pve.New(pve.Options{URL: srv.APIURL(), Username: user, Password: password, HTTPClient: srv.Client(), Timeout: 5 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		return c, c.Login(ctx)
	}
	c, err := login("root@pam", "right")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	if err := c.CreatePool(ctx, "garm-runners", "test"); err != nil {
		t.Fatalf("a write with a ticket must work: %v", err)
	}
	if _, err := login("root@pam", "wrong"); err == nil {
		t.Fatal("a wrong password must fail")
	}
	if _, err := login("tfa@pam", "right"); err == nil || !strings.Contains(err.Error(), "two-factor") {
		t.Fatalf("two-factor error = %v", err)
	}
}

func TestFingerprintPinning(t *testing.T) {
	ctx := context.Background()
	srv := pvefake.New(tokenID, tokenSecret, "pve1")
	defer srv.Close()

	cert, err := pve.ServerCertificate(ctx, srv.APIURL())
	if err != nil {
		t.Fatal(err)
	}
	connect := func(fp string) error {
		c, err := pve.New(pve.Options{URL: srv.APIURL(), TokenID: tokenID, TokenSecret: tokenSecret, TLSFingerprint: fp, Timeout: 5 * time.Second})
		if err != nil {
			return err
		}
		_, err = c.Version(ctx)
		return err
	}
	if err := connect(pve.Fingerprint(cert)); err != nil {
		t.Fatalf("pinned fingerprint: %v", err)
	}
	if err := connect(strings.Repeat("AB:", 31) + "AB"); err == nil || !strings.Contains(err.Error(), "fingerprint") {
		t.Fatalf("wrong fingerprint error = %v", err)
	}
}

func TestAccessAdministration(t *testing.T) {
	ctx := context.Background()
	srv := pvefake.New(tokenID, tokenSecret, "pve1")
	defer srv.Close()
	c := newClient(t, srv, tokenSecret)

	if err := c.CreateRole(ctx, "GarmProvider", []string{"VM.Audit", "VM.Allocate"}); err != nil {
		t.Fatal(err)
	}
	if err := c.SetRolePrivs(ctx, "GarmProvider", []string{"VM.Audit"}); err != nil {
		t.Fatal(err)
	}
	roles, err := c.Roles(ctx)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(roles, func(r pve.Role) bool { return r.ID == "GarmProvider" })
	if i < 0 || !slices.Equal(roles[i].Privs, []string{"VM.Audit"}) || roles[i].Special {
		t.Fatalf("roles = %+v", roles)
	}
	if j := slices.IndexFunc(roles, func(r pve.Role) bool { return r.ID == "PVETemplateUser" }); j < 0 || !roles[j].Special {
		t.Fatalf("built-in role missing: %+v", roles)
	}

	if ok, err := c.UserExists(ctx, "garm@pve"); err != nil || ok {
		t.Fatalf("UserExists = %v, %v", ok, err)
	}
	if err := c.CreateUser(ctx, "garm@pve", "test"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := c.UserExists(ctx, "garm@pve"); !ok {
		t.Fatal("user not created")
	}
	full, secret, err := c.CreateToken(ctx, "garm@pve", "provider", "test", 0)
	if err != nil || full != "garm@pve!provider" || secret == "" {
		t.Fatalf("CreateToken = %q, %q, %v", full, secret, err)
	}
	if toks, err := c.Tokens(ctx, "garm@pve"); err != nil || !slices.Equal(toks, []string{"provider"}) {
		t.Fatalf("Tokens = %v, %v", toks, err)
	}
	if err := c.DeleteToken(ctx, "garm@pve", "provider"); err != nil {
		t.Fatal(err)
	}
	if srv.HasToken("garm@pve!provider") {
		t.Fatal("token not deleted")
	}

	if err := c.GrantUser(ctx, "/pool/garm-runners", "GarmProvider", "garm@pve", true); err != nil {
		t.Fatal(err)
	}
	if err := c.GrantUser(ctx, "/pool/garm-runners", "GarmProvider", "garm@pve", true); err != nil {
		t.Fatal(err)
	}
	acls, err := c.ACLs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(acls) != 1 || acls[0] != (pve.ACL{Path: "/pool/garm-runners", Type: "user", UGID: "garm@pve", RoleID: "GarmProvider", Propagate: true}) {
		t.Fatalf("ACLs = %+v", acls)
	}

	if err := c.CreatePool(ctx, "garm-runners", ""); err != nil {
		t.Fatal(err)
	}
	if pools, err := c.Pools(ctx); err != nil || !slices.Equal(pools, []string{"garm-runners"}) {
		t.Fatalf("Pools = %v, %v", pools, err)
	}
}

func TestStorageAndTemplate(t *testing.T) {
	ctx := context.Background()
	srv := pvefake.New(tokenID, tokenSecret, "pve1", "pve2")
	defer srv.Close()
	srv.AddStorage(pvefake.Storage{ID: "local-lvm", Type: "lvmthin", Content: []string{"images", "rootdir"}})
	c := newClient(t, srv, tokenSecret)

	if err := c.CreateDirStorage(ctx, "garm-cloudinit", "/var/lib/vz/garm-cloudinit", []string{"iso", "import"}, []string{"pve1"}); err != nil {
		t.Fatal(err)
	}
	if err := c.UpdateStorage(ctx, "garm-cloudinit", nil, []string{"pve1", "pve2"}); err != nil {
		t.Fatal(err)
	}
	cfgs, err := c.StorageConfigs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(cfgs, func(s pve.StorageConfig) bool { return s.ID == "garm-cloudinit" })
	if i < 0 || cfgs[i].Path != "/var/lib/vz/garm-cloudinit" || !slices.Equal(cfgs[i].Nodes, []string{"pve1", "pve2"}) ||
		!slices.Equal(cfgs[i].Content, []string{"iso", "import"}) || !cfgs[i].AvailableOn("pve2") {
		t.Fatalf("storage configs = %+v", cfgs)
	}
	ns, err := c.NodeStorages(ctx, "pve1")
	if err != nil || len(ns) != 2 || !ns[0].Active {
		t.Fatalf("NodeStorages = %+v, %v", ns, err)
	}

	image := []byte(strings.Repeat("qcow2", 1000))
	files := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(image) }))
	defer files.Close()
	sum := sha512.Sum512(image)
	d := pve.Download{URL: files.URL + "/img.qcow2", Content: "import", Filename: "garm-debian-13.qcow2", Checksum: hex.EncodeToString(sum[:]), ChecksumAlgorithm: "sha512"}
	if err := c.DownloadURL(ctx, "pve1", "garm-cloudinit", d); err != nil {
		t.Fatal(err)
	}
	bad := d
	bad.Checksum = strings.Repeat("0", 128)
	if err := c.DownloadURL(ctx, "pve1", "garm-cloudinit", bad); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("checksum mismatch error = %v", err)
	}
	vols, err := c.Volumes(ctx, "pve1", "garm-cloudinit", "import")
	if err != nil || !slices.Equal(vols, []string{"garm-cloudinit:import/garm-debian-13.qcow2"}) {
		t.Fatalf("Volumes = %v, %v", vols, err)
	}

	err = c.CreateVM(ctx, "pve1", 7099, map[string]string{
		"name":  "garm-debian-13-build",
		"scsi0": "local-lvm:0,import-from=garm-cloudinit:import/garm-debian-13.qcow2,discard=on",
	})
	if err != nil {
		t.Fatal(err)
	}
	vm, _ := srv.GetVM(7099)
	if vm.Config["scsi0"] != "local-lvm:vm-7099-disk-0,discard=on,size=1M" {
		t.Fatalf("scsi0 = %q", vm.Config["scsi0"])
	}
	if err := c.CreateVM(ctx, "pve1", 7099, map[string]string{"name": "again"}); err == nil || !pve.IsVMIDConflict(err) {
		t.Fatalf("duplicate VMID error = %v", err)
	}

	srv.SetVM(7099, func(vm *pvefake.VM) {
		vm.Status = "running"
		vm.AgentFiles = map[string]string{"/var/lib/garm-template/status": "ok\n"}
	})
	if got, err := c.AgentReadFile(ctx, "pve1", 7099, "/var/lib/garm-template/status"); err != nil || got != "ok\n" {
		t.Fatalf("AgentReadFile = %q, %v", got, err)
	}
	if err := c.ConvertToTemplate(ctx, "pve1", 7099); err == nil {
		t.Fatal("converting a running VM must fail")
	}
	srv.SetVM(7099, func(vm *pvefake.VM) { vm.Status = "stopped" })
	if err := c.ConvertToTemplate(ctx, "pve1", 7099); err != nil {
		t.Fatal(err)
	}
	vm, _ = srv.GetVM(7099)
	if !vm.Template || !strings.HasPrefix(vm.Config["scsi0"], "local-lvm:base-7099-disk-0") {
		t.Fatalf("template = %+v", vm)
	}

	nodes, err := c.ClusterNodes(ctx)
	if err != nil || len(nodes) != 2 || !nodes[0].Local || nodes[0].IP == "" {
		t.Fatalf("ClusterNodes = %+v, %v", nodes, err)
	}
	if br, err := c.Bridges(ctx, "pve1"); err != nil || len(br) != 1 || br[0].Name != "vmbr0" {
		t.Fatalf("Bridges = %+v, %v", br, err)
	}
}
