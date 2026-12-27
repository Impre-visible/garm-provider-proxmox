// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package provider

import (
	"context"
	"regexp"
	"strings"
	"testing"

	commonParams "github.com/cloudbase/garm-provider-common/params"
	"go.yaml.in/yaml/v4"

	"github.com/Impre-visible/garm-provider-proxmox/internal/cloudinit"
	"github.com/Impre-visible/garm-provider-proxmox/internal/pvefake"
)

// testAPIURL is the normalized api_url of baseConfig.
const testAPIURL = "https://pve1.example.lan:8006/api2/json"

// checkNetworkConfig checks a cloud-init network config: DHCP on the card
// with this MAC address, with the MAC address as DHCP client ID.
func checkNetworkConfig(t *testing.T, data []byte, mac string) {
	t.Helper()
	if mac == "" {
		t.Fatal("no MAC address to check the network config against")
	}
	var nc struct {
		Version   int
		Ethernets map[string]struct {
			Match          map[string]string
			DHCP4          bool   `yaml:"dhcp4"`
			DHCP6          bool   `yaml:"dhcp6"`
			DHCPIdentifier string `yaml:"dhcp-identifier"`
		}
	}
	if err := yaml.Unmarshal(data, &nc); err != nil {
		t.Fatalf("network config is not YAML: %v\n%s", err, data)
	}
	eth, ok := nc.Ethernets["net0"]
	if nc.Version != 2 || len(nc.Ethernets) != 1 || !ok {
		t.Fatalf("unexpected network config:\n%s", data)
	}
	if eth.Match["macaddress"] != strings.ToLower(mac) || !eth.DHCP4 || !eth.DHCP6 || eth.DHCPIdentifier != "mac" {
		t.Fatalf("network config for %s:\n%s", mac, data)
	}
}

func TestStableMAC(t *testing.T) {
	// Changing how the address is derived gives every runner a new DHCP
	// lease after an upgrade: keep these values.
	for vmid, want := range map[int]string{7000: "02:9D:5D:00:1B:58", 7099: "02:9D:5D:00:1B:BB"} {
		if got := stableMAC(controllerID, testAPIURL, vmid); got != want {
			t.Errorf("stableMAC(%d) = %s, want %s", vmid, got, want)
		}
	}
	// The check of pve-common: a unicast address.
	unicast := regexp.MustCompile(`(?i)^[0-9a-f][02468ace](:[0-9a-f]{2}){5}$`)
	seen := map[string]bool{}
	for vmid := 100; vmid < 100+5000; vmid++ {
		mac := stableMAC(controllerID, testAPIURL, vmid)
		if !unicast.MatchString(mac) || !strings.HasPrefix(mac, "02:") {
			t.Fatalf("stableMAC(%d) = %s is not a locally administered unicast address", vmid, mac)
		}
		if seen[mac] {
			t.Fatalf("stableMAC(%d) = %s is used twice", vmid, mac)
		}
		seen[mac] = true
	}
	if stableMAC("other-controller", testAPIURL, 7000) == stableMAC(controllerID, testAPIURL, 7000) {
		t.Error("two controllers get the same address")
	}
	if stableMAC(controllerID, "https://pve9.example.lan:8006/api2/json", 7000) == stableMAC(controllerID, testAPIURL, 7000) {
		t.Error("two clusters get the same address")
	}
}

func TestNetMAC(t *testing.T) {
	mac := "02:9D:5D:00:1B:58"
	for _, c := range []struct{ in, mac, with string }{
		{"virtio=BC:24:11:AA:BB:CC,bridge=vmbr0,firewall=1", "BC:24:11:AA:BB:CC", "virtio=" + mac + ",bridge=vmbr0,firewall=1"},
		{"e1000=BC:24:11:AA:BB:CC", "BC:24:11:AA:BB:CC", "e1000=" + mac},
		{"model=virtio,macaddr=BC:24:11:AA:BB:CC,bridge=vmbr0", "BC:24:11:AA:BB:CC", "model=virtio,macaddr=" + mac + ",bridge=vmbr0"},
		{"model=virtio,bridge=vmbr0", "", "model=virtio,bridge=vmbr0,macaddr=" + mac},
		{"virtio,bridge=vmbr0", "", "virtio=" + mac + ",bridge=vmbr0"},
	} {
		if got := netMAC(c.in); got != c.mac {
			t.Errorf("netMAC(%q) = %q, want %q", c.in, got, c.mac)
		}
		if got := withMAC(c.in, mac); got != c.with {
			t.Errorf("withMAC(%q) = %q, want %q", c.in, got, c.with)
		}
	}
}

// TestRunnerKeepsVMIDMAC checks that a runner gets the MAC address of the
// older runner that had its VMID, so the DHCP server reuses its lease.
func TestRunnerKeepsVMIDMAC(t *testing.T) {
	e := newEnv(t, "")
	// Only VMID 7001 is free.
	for id := 7000; id <= 7099; id++ {
		if _, used := e.srv.GetVM(id); !used && id != 7001 {
			e.srv.AddVM(pvefake.VM{VMID: id, Node: "pve1", Config: map[string]string{"name": "busy"}})
		}
	}
	p := e.provider(t, nil)
	ctx := context.Background()
	var macs []string
	for _, name := range []string{"garm-first", "garm-second"} {
		inst, err := p.CreateInstance(ctx, bootstrap(name))
		if err != nil || inst.Status != commonParams.InstanceRunning {
			t.Fatalf("CreateInstance(%s) = %+v, %v", name, inst, err)
		}
		vm, _ := e.vmNamed(name)
		if vm.VMID != 7001 {
			t.Fatalf("%s has VMID %d", name, vm.VMID)
		}
		macs = append(macs, netMAC(vm.Config["net0"]))
		if err := p.DeleteInstance(ctx, name); err != nil {
			t.Fatal(err)
		}
	}
	if macs[0] != "02:9D:5D:00:1B:59" || macs[1] != macs[0] {
		t.Fatalf("MAC addresses %v, want 02:9D:5D:00:1B:59 twice", macs)
	}
	e.assertUntouched(t)
}

func TestRandomMAC(t *testing.T) {
	e := newEnv(t, "")
	e.cfg.VM.RandomMAC = true
	p := e.provider(t, nil)
	inst, err := p.CreateInstance(context.Background(), bootstrap("garm-random"))
	if err != nil || inst.Status != commonParams.InstanceRunning {
		t.Fatalf("CreateInstance() = %+v, %v", inst, err)
	}
	vm, _ := e.vmNamed("garm-random")
	tmpl, _ := e.srv.GetVM(9000)
	mac := netMAC(vm.Config["net0"])
	if !strings.HasPrefix(mac, "BC:24:11:") || mac == netMAC(tmpl.Config["net0"]) {
		t.Fatalf("net0 = %q, want the MAC address Proxmox gave the clone", vm.Config["net0"])
	}
	iso, _ := e.srv.Volume("local:iso/garm-random-cidata.iso")
	nc, err := cloudinit.ReadISOFile(iso, "network-config")
	if err != nil {
		t.Fatal(err)
	}
	checkNetworkConfig(t, nc, mac)
}

// TestSnippetTemplateIPConfig checks that a template with an ipconfig0 keeps
// the network config Proxmox writes from it.
func TestSnippetTemplateIPConfig(t *testing.T) {
	e := newEnv(t, `
[cloud_init]
method = "snippet"
[cloud_init.ssh]
private_key_file = "/etc/garm/id_ed25519"
known_hosts_file = "/etc/garm/known_hosts"
`)
	e.srv.SetVM(9000, func(v *pvefake.VM) { v.Config["ipconfig0"] = "ip=dhcp,ip6=auto" })
	store := &memSnippets{files: map[string][]byte{}}
	p := e.provider(t, store)
	inst, err := p.CreateInstance(context.Background(), bootstrap("garm-ipcfg"))
	if err != nil || inst.Status != commonParams.InstanceRunning {
		t.Fatalf("CreateInstance() = %+v, %v", inst, err)
	}
	vm, _ := e.vmNamed("garm-ipcfg")
	if strings.Contains(vm.Config["cicustom"], "network=") || vm.Config["ipconfig0"] != "ip=dhcp,ip6=auto" {
		t.Fatalf("cicustom = %q, ipconfig0 = %q", vm.Config["cicustom"], vm.Config["ipconfig0"])
	}
	if _, ok := store.files["pve1/garm-ipcfg-network-config.yaml"]; ok {
		t.Fatal("a network snippet was written")
	}
	if !strings.HasPrefix(netMAC(vm.Config["net0"]), "02:9D:5D:") {
		t.Fatalf("net0 = %q, want the MAC address of the VMID", vm.Config["net0"])
	}
}
