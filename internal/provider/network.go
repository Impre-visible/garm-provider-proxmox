// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package provider

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"strings"
)

// Proxmox gives every clone a new random MAC address. Runners live for one
// job, so a busy pool sends the DHCP server a new device every few minutes,
// and each one holds a lease until it expires: a home router with a range
// of 200 addresses and 12-hour leases runs out after 200 jobs in half a
// day, and new runners (and other devices) then get no IPv4 address. A MAC
// address derived from the VMID, and a DHCP client ID derived from the MAC
// address, make a new runner look like the older one that had its VMID, so
// the runners never hold more leases than there are VMIDs in the range.

// macRe matches a MAC address.
var macRe = regexp.MustCompile(`^[0-9A-Fa-f]{2}(:[0-9A-Fa-f]{2}){5}$`)

// stableMAC returns the MAC address of net0 for a VMID. The first byte,
// 0x02, marks a locally administered unicast address. The next two bytes
// come from the controller ID and the API URL, so that two installations
// on one network do not share addresses. The last three bytes are the
// VMID: config validation keeps the range under 2^24 VMIDs.
func stableMAC(controllerID, apiURL string, vmid int) string {
	sum := sha256.Sum256([]byte(controllerID + "\n" + apiURL))
	v := vmid & 0xFFFFFF
	return fmt.Sprintf("02:%02X:%02X:%02X:%02X:%02X", sum[0], sum[1], v>>16, v>>8&0xFF, v&0xFF)
}

// netMAC returns the MAC address of a network device such as
// "virtio=BC:24:11:00:00:01,bridge=vmbr0", or "" when it has none yet.
func netMAC(v string) string {
	if mac, ok := property(v, "macaddr"); ok {
		return mac
	}
	first, _, _ := strings.Cut(v, ",")
	if _, mac, ok := strings.Cut(first, "="); ok && macRe.MatchString(mac) {
		return mac
	}
	return ""
}

// withMAC sets the MAC address of a network device. Proxmox writes it as
// the value of the model ("virtio=<MAC>"), or as macaddr when the model is
// written as "model=virtio".
func withMAC(v, mac string) string {
	if _, ok := property(v, "macaddr"); ok {
		return setProperty(v, "macaddr", mac)
	}
	first, rest, hasRest := strings.Cut(v, ",")
	model, _, _ := strings.Cut(first, "=")
	if model == "model" {
		return setProperty(v, "macaddr", mac)
	}
	v = model + "=" + mac
	if hasRest {
		v += "," + rest
	}
	return v
}

// networkConfig returns the cloud-init network config of a runner: DHCP on
// the network card with this MAC address, as cloud-init does when it gets
// no network config, but with the MAC address as DHCP client ID. Without
// it, systemd-networkd sends an ID derived from the machine ID, which is
// new in every runner, and DHCP servers that go by the client ID (dnsmasq,
// for example) would still give each runner a new lease.
func networkConfig(mac string) string {
	return `version: 2
ethernets:
  net0:
    match:
      macaddress: "` + strings.ToLower(mac) + `"
    dhcp4: true
    dhcp6: true
    dhcp-identifier: mac
`
}
