// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package setup

import (
	"bytes"
	"context"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Impre-visible/garm-provider-proxmox/internal/config"
	"github.com/Impre-visible/garm-provider-proxmox/internal/pve"
	"github.com/Impre-visible/garm-provider-proxmox/internal/pvefake"
)

const (
	adminTokenID = "root@pam!admin"
	adminSecret  = "11111111-1111-1111-1111-111111111111"
)

// testbed is a fake Proxmox VE node plus a fake image mirror.
type testbed struct {
	t       *testing.T
	srv     *pvefake.Server
	images  *httptest.Server
	dir     string // config files
	pveDir  string // fake /etc/pve
	catalog []Image
	stderr  *syncBuffer
	stdout  *syncBuffer
	// pveum records the pveum calls.
	pveum [][]string
	mu    sync.Mutex
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func newTestbed(t *testing.T) *testbed {
	t.Helper()
	pve.TaskPollInterval = time.Millisecond
	TemplatePollInterval = time.Millisecond
	TemplateSetupTimeout = 5 * time.Second

	tb := &testbed{t: t, dir: t.TempDir(), pveDir: t.TempDir(), stderr: &syncBuffer{}, stdout: &syncBuffer{}}
	tb.srv = pvefake.New("garm@pve!unused", "unused", "pve1")
	t.Cleanup(tb.srv.Close)
	tb.srv.AddToken(adminTokenID, adminSecret)
	tb.srv.AddStorage(pvefake.Storage{ID: "local", Type: "dir", Path: "/var/lib/vz", Content: []string{"iso", "vztmpl", "backup"}})
	tb.srv.AddStorage(pvefake.Storage{ID: "local-lvm", Type: "lvmthin", Content: []string{"images", "rootdir"}})
	tb.srv.AddStorage(pvefake.Storage{ID: "VM-Thin", Type: "lvmthin", Content: []string{"images"}})
	tb.srv.AddVM(pvefake.VM{VMID: 1003, Node: "pve1", Config: map[string]string{"name": "precious"}})
	tb.srv.AddVM(pvefake.VM{VMID: 8000, Node: "pve1", Config: map[string]string{"name": "also-precious"}})
	// Like a real guest, the setup VM reports its progress, then powers off.
	tb.srv.BootHook = func(vm *pvefake.VM) {
		if strings.HasSuffix(vm.Config["name"], "-build") {
			vm.AgentFiles = map[string]string{setupStatusFile: "running: installing Docker\n"}
			vm.PowerOffAfterPolls = 3
			// pvestatd publishes the build VM while it runs. Its name and
			// template flag in /cluster/resources stay out of date after
			// init renames and converts it.
			vm.Publish()
		}
	}

	image := []byte(strings.Repeat("fake qcow2 image ", 4096))
	sum := sha512.Sum512(image)
	mux := http.NewServeMux()
	mux.HandleFunc("/debian/latest/debian-13-genericcloud-amd64.qcow2", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(image) })
	mux.HandleFunc("/debian/latest/SHA512SUMS", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, "%s  debian-13-genericcloud-amd64.raw\n%s  debian-13-genericcloud-amd64.qcow2\n", strings.Repeat("0", 128), hex.EncodeToString(sum[:]))
	})
	tb.images = httptest.NewServer(mux)
	t.Cleanup(tb.images.Close)
	tb.catalog = []Image{{
		ID: "debian-13", Name: "Debian 13 (trixie)",
		URL:     tb.images.URL + "/debian/latest/debian-13-genericcloud-amd64.qcow2",
		SumsURL: tb.images.URL + "/debian/latest/SHA512SUMS", SumAlgo: "sha512", Template: "garm-debian-13",
	}}

	// The node certificate and the cluster CA are the fake server's
	// self-signed certificate.
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tb.srv.Certificate().Raw})
	if err := os.MkdirAll(filepath.Join(tb.pveDir, "local"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"local/pve-ssl.pem", "pve-root-ca.pem"} {
		if err := os.WriteFile(filepath.Join(tb.pveDir, f), certPEM, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return tb
}

// env returns a local-mode environment: root on a node, pveum stubbed.
func (tb *testbed) env(stdin string, interactive bool) Env {
	return Env{
		Stdin: strings.NewReader(stdin), Stdout: tb.stdout, Stderr: tb.stderr,
		Interactive: interactive,
		Getenv:      func(string) string { return "" },
		IsRoot:      func() bool { return true },
		PVEDir:      tb.pveDir,
		LocalAPIURL: tb.srv.URL,
		Catalog:     tb.catalog,
		Command:     tb.pveumStub,
	}
}

func (tb *testbed) pveumStub(_ context.Context, name string, args ...string) ([]byte, error) {
	tb.mu.Lock()
	tb.pveum = append(tb.pveum, append([]string{name}, args...))
	tb.mu.Unlock()
	if name != "pveum" || len(args) < 5 || args[0] != "user" || args[1] != "token" || args[3] != "root@pam" {
		return nil, fmt.Errorf("unexpected command %s %v", name, args)
	}
	full := "root@pam!" + args[4]
	switch args[2] {
	case "add":
		if !slices.Contains(args, "--privsep") || !slices.Contains(args, "--expire") {
			return nil, fmt.Errorf("token add without --privsep or --expire: %v", args)
		}
		secret := "22222222-2222-2222-2222-222222222222"
		tb.srv.AddToken(full, secret)
		return json.Marshal(map[string]any{"full-tokenid": full, "value": secret, "info": map[string]any{"privsep": 0}})
	case "remove":
		tb.srv.RemoveToken(full)
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected pveum call %v", args)
}

func (tb *testbed) options(extra ...func(*Options)) Options {
	o := Options{
		VMIDRange:       "7000-7099",
		DiskStorage:     "VM-Thin",
		ProviderAPIURL:  tb.srv.URL,
		ConfigFile:      filepath.Join(tb.dir, "garm-provider-proxmox.toml"),
		TokenSecretFile: filepath.Join(tb.dir, "proxmox-token-secret"),
		CACertOut:       filepath.Join(tb.dir, "pve-root-ca.pem"),
		Yes:             true,
	}
	for _, f := range extra {
		f(&o)
	}
	return o
}

func (tb *testbed) run(o Options, env Env) error {
	tb.t.Helper()
	err := Run(context.Background(), o, env)
	if testing.Verbose() {
		tb.t.Logf("stderr:\n%s\nstdout:\n%s", tb.stderr.String(), tb.stdout.String())
	}
	return err
}

func (tb *testbed) noSecretLeak(secrets ...string) {
	tb.t.Helper()
	for _, s := range secrets {
		if s == "" {
			continue
		}
		if strings.Contains(tb.stdout.String(), s) || strings.Contains(tb.stderr.String(), s) {
			tb.t.Fatalf("output leaks a secret")
		}
	}
}

func TestLocalInit(t *testing.T) {
	tb := newTestbed(t)
	o := tb.options()
	if err := tb.run(o, tb.env("", false)); err != nil {
		t.Fatalf("init: %v\n%s", err, tb.stderr.String())
	}
	srv := tb.srv

	// The temporary root token is gone.
	for _, call := range tb.pveum {
		if call[3] == "add" && srv.HasToken("root@pam!"+call[5]) {
			t.Fatal("the temporary root token was not removed")
		}
	}
	if len(tb.pveum) != 2 {
		t.Fatalf("pveum calls = %v", tb.pveum)
	}

	if !srv.HasPool("garm-runners") || !srv.HasUser("garm@pve") {
		t.Fatal("pool or user missing")
	}
	privs, _ := srv.Role("GarmProvider")
	if !slices.Contains(privs, "VM.GuestAgent.Audit") || slices.Contains(privs, "VM.Monitor") || len(privs) != 11 {
		t.Fatalf("GarmProvider privileges = %v", privs)
	}
	st, ok := srv.GetStorage("garm-cloudinit")
	if !ok || st.Path != "/var/lib/vz/garm-cloudinit" || !slices.Equal(st.Content, []string{"iso", "import"}) || !slices.Equal(st.Nodes, []string{"pve1"}) {
		t.Fatalf("ISO storage = %+v", st)
	}

	// The template.
	vm, ok := srv.GetVM(7099)
	if !ok || !vm.Template || vm.Config["name"] != "garm-debian-13" || vm.Config["tags"] != "garm-template" {
		t.Fatalf("template = %+v", vm)
	}
	for k, want := range map[string]string{"cpu": "x86-64-v2-AES", "net0": "virtio,bridge=vmbr0", "agent": "enabled=1", "serial0": "socket"} {
		if vm.Config[k] != want {
			t.Errorf("template %s = %q, want %q", k, vm.Config[k], want)
		}
	}
	if !strings.HasPrefix(vm.Config["scsi0"], "VM-Thin:base-7099-disk-0,discard=on,iothread=1,size=8G") {
		t.Errorf("template scsi0 = %q", vm.Config["scsi0"])
	}
	if _, ok := vm.Config["ide2"]; ok {
		t.Error("the setup ISO is still attached")
	}
	if vols := srv.Volumes(); len(vols) != 0 {
		t.Errorf("volumes left behind: %v", vols)
	}
	if !strings.Contains(tb.stderr.String(), "setup: running: installing Docker") {
		t.Error("the setup progress was not reported")
	}

	// Permissions.
	acls := srv.ACLs()
	want := []pvefake.ACL{
		{Path: "/pool/garm-runners", Type: "user", UGID: "garm@pve", Role: "GarmProvider", Propagate: true},
		{Path: "/storage/VM-Thin", Type: "user", UGID: "garm@pve", Role: "GarmDiskStorage"},
		{Path: "/storage/garm-cloudinit", Type: "user", UGID: "garm@pve", Role: "GarmCloudInitStorage"},
		{Path: "/sdn/zones/localnetwork/vmbr0", Type: "user", UGID: "garm@pve", Role: "PVESDNUser", Propagate: true},
		{Path: "/vms/7099", Type: "user", UGID: "garm@pve", Role: "PVETemplateUser"},
	}
	if !slices.Equal(acls, want) {
		t.Fatalf("ACLs = %+v", acls)
	}

	// The files.
	secret, err := os.ReadFile(o.TokenSecretFile)
	if err != nil || strings.TrimSpace(string(secret)) != srv.TokenSecretOf("garm@pve!provider") {
		t.Fatalf("token secret file: %v", err)
	}
	if fi, _ := os.Stat(o.TokenSecretFile); fi.Mode().Perm() != 0o600 {
		t.Fatalf("token secret file mode = %v", fi.Mode())
	}
	cfg, err := config.Load(o.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Proxmox.TokenID != "garm@pve!provider" || cfg.Proxmox.CACertFile != o.CACertOut || cfg.VM.Template != "garm-debian-13" ||
		cfg.VM.VMIDMin != 7000 || cfg.VM.VMIDMax != 7099 || cfg.VM.Pool != "garm-runners" || cfg.CloudInit.Storage != "garm-cloudinit" ||
		!slices.Equal(cfg.VM.Nodes, []string{"pve1"}) || len(cfg.Flavors) != 3 || cfg.VM.CloneMode != config.CloneLinked {
		t.Fatalf("config = %+v", cfg)
	}
	data, _ := os.ReadFile(o.ConfigFile)
	if strings.Contains(string(data), strings.TrimSpace(string(secret))) {
		t.Fatal("the config file contains the token secret")
	}
	if !strings.Contains(string(data), "\n[flavors.small]\n") {
		t.Fatalf("flavor tables should use bare keys:\n%s", data)
	}
	if !strings.Contains(tb.stdout.String(), `provider_type = "external"`) || !strings.Contains(tb.stdout.String(), `interface_version = "v0.1.1"`) {
		t.Fatalf("summary = %s", tb.stdout.String())
	}
	tb.noSecretLeak(strings.TrimSpace(string(secret)), "22222222-2222-2222-2222-222222222222")

	// Nothing else was touched.
	if ids := srv.VMIDs(); !slices.Equal(ids, []int{1003, 7099, 8000}) {
		t.Fatalf("VMIDs = %v", ids)
	}

	// A second run keeps everything.
	before := len(srv.Requests())
	if err := tb.run(o, tb.env("", false)); err != nil {
		t.Fatalf("second init: %v\n%s", err, tb.stderr.String())
	}
	secret2, _ := os.ReadFile(o.TokenSecretFile)
	if !bytes.Equal(secret, secret2) {
		t.Fatal("the second run replaced a working token")
	}
	if ids := srv.VMIDs(); !slices.Equal(ids, []int{1003, 7099, 8000}) {
		t.Fatalf("VMIDs after the second run = %v", ids)
	}
	for _, r := range srv.Requests()[before:] {
		if strings.HasPrefix(r, "POST") && !strings.HasPrefix(r, "POST /access/ticket") {
			t.Errorf("the second run changed something: %s", r)
		}
	}
	if len(srv.ACLs()) != 5 {
		t.Fatalf("ACLs after the second run = %+v", srv.ACLs())
	}
}

func TestRebuildTemplate(t *testing.T) {
	tb := newTestbed(t)
	if err := tb.run(tb.options(), tb.env("", false)); err != nil {
		t.Fatalf("init: %v", err)
	}
	// A runner is a linked clone of the template.
	tb.srv.AddVM(pvefake.VM{VMID: 7000, Node: "pve1", Config: map[string]string{
		"name": "garm-runner-1", "tags": "garm;garm-ctrl-abc", "scsi0": "VM-Thin:base-7099-disk-0/vm-7000-disk-0,size=8G",
	}})

	// The provider finds the template by its name: at every step of the
	// rebuild, a template has it, and no VM that is not a template.
	var bad []string
	tb.srv.AfterRequest = func(req string, vms map[int]*pvefake.VM) {
		templates, others := 0, 0
		for _, vm := range vms {
			switch {
			case vm.Config["name"] != "garm-debian-13":
			case vm.Template:
				templates++
			default:
				others++
			}
		}
		if templates == 0 || others > 0 {
			bad = append(bad, fmt.Sprintf("after %s: %d templates and %d other VMs", req, templates, others))
		}
	}
	rebuild := tb.options(func(o *Options) { o.RebuildTemplate = true })
	if err := tb.run(rebuild, tb.env("", false)); err != nil {
		t.Fatalf("rebuild: %v\n%s", err, tb.stderr.String())
	}
	tb.srv.AfterRequest = nil
	if len(bad) > 0 {
		t.Fatalf("the template name was not always held by a template, and only templates:\n%s", strings.Join(bad, "\n"))
	}
	newVM, _ := tb.srv.GetVM(7098)
	oldVM, _ := tb.srv.GetVM(7099)
	if !newVM.Template || newVM.Config["name"] != "garm-debian-13" {
		t.Fatalf("new template = %+v", newVM)
	}
	if !oldVM.Template || oldVM.Config["name"] != "garm-debian-13-old-7099" {
		t.Fatalf("old template = %+v", oldVM)
	}

	// Once the runner is gone, the next run removes the old template.
	tb.srv.SetVM(7000, func(vm *pvefake.VM) { vm.Config["scsi0"] = "VM-Thin:vm-7000-disk-0" })
	if err := tb.run(tb.options(), tb.env("", false)); err != nil {
		t.Fatalf("third run: %v", err)
	}
	if _, ok := tb.srv.GetVM(7099); ok {
		t.Fatal("the old template was not removed")
	}
	cfg, _ := config.Load(rebuild.ConfigFile)
	if cfg.VM.Template != "garm-debian-13" {
		t.Fatalf("template = %q", cfg.VM.Template)
	}
	if !slices.ContainsFunc(tb.srv.ACLs(), func(a pvefake.ACL) bool { return a.Path == "/vms/7098" }) {
		t.Fatal("no ACL for the new template")
	}
}

func TestStorageWithoutLinkedClones(t *testing.T) {
	tb := newTestbed(t)
	tb.srv.AddStorage(pvefake.Storage{ID: "san", Type: "lvm", Content: []string{"images", "rootdir"}})
	tb.srv.AddStorage(pvefake.Storage{ID: "lun", Type: "iscsi", Content: []string{"images"}})

	// An iSCSI storage cannot receive a new disk.
	err := tb.run(tb.options(func(o *Options) { o.DiskStorage = "lun" }), tb.env("", false))
	if err == nil || !strings.Contains(err.Error(), `storage "lun" cannot hold VM disks`) {
		t.Fatalf("error = %v", err)
	}

	// LVM holds the template, and the runners are full copies.
	o := tb.options(func(o *Options) { o.DiskStorage = "san" })
	if err := tb.run(o, tb.env("", false)); err != nil {
		t.Fatalf("init: %v\n%s", err, tb.stderr.String())
	}
	cfg, err := config.Load(o.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.VM.CloneMode != config.CloneFull {
		t.Fatalf("clone_mode = %q, want full", cfg.VM.CloneMode)
	}
	if !strings.Contains(tb.stderr.String(), "san (lvm) cannot hold linked clones") {
		t.Fatalf("the plan does not explain the full clones:\n%s", tb.stderr.String())
	}
}

func TestSDNVNet(t *testing.T) {
	tb := newTestbed(t)
	tb.srv.AddVNet("runners", "lab")
	o := tb.options(func(o *Options) { o.Bridge = "runners" })
	if err := tb.run(o, tb.env("", false)); err != nil {
		t.Fatalf("init: %v\n%s", err, tb.stderr.String())
	}
	want := pvefake.ACL{Path: "/sdn/zones/lab/runners", Type: "user", UGID: "garm@pve", Role: "PVESDNUser", Propagate: true}
	acls := tb.srv.ACLs()
	if !slices.Contains(acls, want) {
		t.Fatalf("no SDN.Use on the VNet in its zone: %+v", acls)
	}
	for _, a := range acls {
		if strings.HasPrefix(a.Path, "/sdn/zones/localnetwork/") {
			t.Fatalf("permission on the wrong zone: %+v", a)
		}
	}
	cfg, err := config.Load(o.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.VM.Bridge != "runners" {
		t.Fatalf("bridge = %q", cfg.VM.Bridge)
	}
}

func TestRangeWithForeignGuests(t *testing.T) {
	tb := newTestbed(t)
	o := tb.options(func(o *Options) { o.VMIDRange = "1000-1099" })
	err := tb.run(o, tb.env("", false))
	if err == nil || !strings.Contains(err.Error(), `1003 (VM "precious" on pve1)`) {
		t.Fatalf("error = %v", err)
	}
	if tb.srv.HasPool("garm-runners") || tb.srv.HasUser("garm@pve") {
		t.Fatal("init changed the cluster before refusing the range")
	}
	if len(tb.pveum) != 2 {
		t.Fatalf("the temporary token was not removed: %v", tb.pveum)
	}
}

func TestSetupFailureAndRetry(t *testing.T) {
	tb := newTestbed(t)
	tb.srv.BootHook = func(vm *pvefake.VM) {
		vm.AgentFiles = map[string]string{
			setupStatusFile: "failed: installing Docker\n",
			setupLogFile:    "==> installing Docker\nE: Unable to locate package docker-ce\nERROR: installing Docker\n",
		}
	}
	o := tb.options()
	err := tb.run(o, tb.env("", false))
	if err == nil || !strings.Contains(err.Error(), "failed: installing Docker") || !strings.Contains(err.Error(), "Unable to locate package") {
		t.Fatalf("error = %v", err)
	}
	vm, ok := tb.srv.GetVM(7099)
	if !ok || vm.Config["name"] != "garm-debian-13-build" || vm.Status != "running" {
		t.Fatalf("the failed setup VM should be kept running: %+v", vm)
	}

	// The next run removes it and starts again.
	tb.srv.BootHook = func(vm *pvefake.VM) { vm.PowerOffAfterPolls = 2 }
	if err := tb.run(o, tb.env("", false)); err != nil {
		t.Fatalf("retry: %v\n%s", err, tb.stderr.String())
	}
	if vm, _ := tb.srv.GetVM(7099); !vm.Template || vm.Config["name"] != "garm-debian-13" {
		t.Fatalf("template after retry = %+v", vm)
	}
}

func TestSetupTimeout(t *testing.T) {
	tb := newTestbed(t)
	tb.srv.BootHook = nil // the VM never powers off
	TemplateSetupTimeout = 50 * time.Millisecond
	err := tb.run(tb.options(), tb.env("", false))
	if err == nil || !strings.Contains(err.Error(), "open the console of VM 7099") {
		t.Fatalf("error = %v", err)
	}
}

func TestProxmox8(t *testing.T) {
	tb := newTestbed(t)
	tb.srv.Version = "8.3.5"
	if err := tb.run(tb.options(), tb.env("", false)); err == nil || !strings.Contains(err.Error(), "8.4 or later") {
		t.Fatalf("error = %v", err)
	}
	tb.srv.Version = "8.4.1"
	if err := tb.run(tb.options(), tb.env("", false)); err != nil {
		t.Fatal(err)
	}
	privs, _ := tb.srv.Role("GarmProvider")
	if !slices.Contains(privs, "VM.Monitor") || slices.Contains(privs, "VM.GuestAgent.Audit") {
		t.Fatalf("privileges on 8.4 = %v", privs)
	}
}

func TestRemoteInteractive(t *testing.T) {
	tb := newTestbed(t)
	tb.srv.AddPassword("root@pam", "admin-password", false)
	tb.srv.AddNode(pvefake.Node{Name: "pve2", Online: true, MaxMem: 32 << 30, IP: "192.0.2.11", Bridges: []string{"vmbr0", "vmbr1"}})
	tb.srv.SetVM(1003, func(vm *pvefake.VM) {}) // unchanged
	env := tb.env(strings.Join([]string{
		"y",           // trust the certificate
		"",            // administrator account: root@pam
		"pve1, pve2",  // nodes
		"oops",        // VMID range: invalid, asked again
		"16000-16999", // VMID range
		"",            // image: debian-13
		"n",           // no Docker
		"local-lvm",   // disk storage
		"",            // bridge: vmbr0
		"30",          // VLAN
		"",            // provider API URL: the admin URL
		"",            // proceed
	}, "\n")+"\n", true)
	env.IsRoot = func() bool { return false }
	env.ReadPassword = func() (string, error) { return "admin-password", nil }
	o := Options{
		APIURL:          tb.srv.URL,
		ConfigFile:      filepath.Join(tb.dir, "config.toml"),
		TokenSecretFile: filepath.Join(tb.dir, "secret"),
		CACertOut:       filepath.Join(tb.dir, "ca.pem"),
	}
	if err := tb.run(o, env); err != nil {
		t.Fatalf("init: %v\n%s", err, tb.stderr.String())
	}
	out := tb.stderr.String()
	if !strings.Contains(out, "invalid VMID range") || !strings.Contains(out, "Trust this certificate?") {
		t.Fatalf("questions:\n%s", out)
	}
	cfg, err := config.Load(o.ConfigFile)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Proxmox.TLSFingerprint == "" || cfg.Proxmox.CACertFile != "" {
		t.Fatalf("TLS settings = %+v", cfg.Proxmox)
	}
	if cfg.VM.VMIDMin != 16000 || cfg.VM.VMIDMax != 16999 || cfg.VM.VLAN != 30 || !slices.Equal(cfg.VM.Nodes, []string{"pve1", "pve2"}) {
		t.Fatalf("config = %+v", cfg.VM)
	}
	// local-lvm is not shared: one template per node.
	a, _ := tb.srv.GetVM(16999)
	b, _ := tb.srv.GetVM(16998)
	if !a.Template || !b.Template || a.Node == b.Node || a.Config["net0"] != "virtio,bridge=vmbr0,tag=30" {
		t.Fatalf("templates = %+v / %+v", a, b)
	}
	if setup := a.Config["description"]; !strings.Contains(setup, "Docker: no") {
		t.Fatalf("description = %q", setup)
	}
	tb.noSecretLeak("admin-password", tb.srv.TokenSecretOf("garm@pve!provider"))
}

func TestRemoteNeedsCredentials(t *testing.T) {
	tb := newTestbed(t)
	env := tb.env("", false)
	env.IsRoot = func() bool { return false }
	err := tb.run(tb.options(), env)
	if err == nil || !strings.Contains(err.Error(), "--api-url") {
		t.Fatalf("error = %v", err)
	}
	cert, _ := pve.ServerCertificate(context.Background(), tb.srv.URL)
	o := tb.options(func(o *Options) {
		o.APIURL = tb.srv.URL
		o.AdminTokenID = adminTokenID
		o.TLSFingerprint = pve.Fingerprint(cert)
	})
	env.Getenv = func(k string) string {
		if k == EnvAdminTokenSecret {
			return adminSecret
		}
		return ""
	}
	if err := tb.run(o, env); err != nil {
		t.Fatalf("init with an admin token: %v\n%s", err, tb.stderr.String())
	}
	tb.noSecretLeak(adminSecret)
}

func TestCustomISOStorageMustBeReady(t *testing.T) {
	tb := newTestbed(t)
	o := tb.options(func(o *Options) { o.ISOStorage = "local" })
	err := tb.run(o, tb.env("", false))
	if err == nil || !strings.Contains(err.Error(), "storage local lacks content types import") {
		t.Fatalf("error = %v", err)
	}
	if st, _ := tb.srv.GetStorage("local"); slices.Contains(st.Content, "import") {
		t.Fatal("init changed a storage it does not own")
	}
}

func TestFindChecksum(t *testing.T) {
	list := "abc123  other.img\nDEF456 *noble-server-cloudimg-amd64.img\n"
	if got, err := findChecksum(strings.NewReader(list), "noble-server-cloudimg-amd64.img"); err != nil || got != "def456" {
		t.Fatalf("findChecksum = %q, %v", got, err)
	}
	if _, err := findChecksum(strings.NewReader(list), "missing.img"); err == nil {
		t.Fatal("a missing file must fail")
	}
}

func TestSetupUserData(t *testing.T) {
	ud := setupUserData(false)
	if !strings.HasPrefix(ud, "#cloud-config\n") || !strings.Contains(ud, "GARM_DOCKER=0") || !strings.Contains(ud, "condition: [test, -f, /var/lib/garm-template/done]") {
		t.Fatalf("user data:\n%s", ud)
	}
}

func TestParseFlags(t *testing.T) {
	var stderr bytes.Buffer
	o, err := ParseFlags([]string{"--nodes", "pve1, pve2", "--vmid-range", "16000-16999", "--no-docker", "-y"}, &stderr)
	if err != nil || !slices.Equal(o.Nodes, []string{"pve1", "pve2"}) || o.VMIDRange != "16000-16999" || !o.NoDocker || !o.Yes {
		t.Fatalf("ParseFlags = %+v, %v", o, err)
	}
	if o.ConfigFile != DefaultConfigFile {
		t.Fatalf("config default = %q", o.ConfigFile)
	}
	for _, bad := range [][]string{
		{"--insecure-skip-verify", "--tls-fingerprint", "x"},
		{"--admin-user", "root@pam", "--admin-token-id", "a@pam!b"},
		{"extra"},
		{"--vlan", "5000"},
	} {
		if _, err := ParseFlags(bad, &stderr); err == nil {
			t.Errorf("ParseFlags(%v) must fail", bad)
		}
	}
}

func TestTOMLKey(t *testing.T) {
	for in, want := range map[string]string{
		"small":    "small",
		"big-2_x":  "big-2_x",
		"pve1.lan": `"pve1.lan"`,
		"a b":      `"a b"`,
		"":         `""`,
	} {
		if got := tomlKey(in); got != want {
			t.Errorf("tomlKey(%q) = %s, want %s", in, got, want)
		}
	}
}
