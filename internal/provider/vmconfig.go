// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package provider

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	proxmox "github.com/luthermonson/go-proxmox"
)

// Helpers that read and write Proxmox "property strings" such as
// "virtio=BC:24:11:00:00:01,bridge=vmbr0,firewall=1".

var diskKeyRe = regexp.MustCompile(`^(ide|sata|scsi|virtio)\d+$`)

// property returns the value of key in a property string. The first
// element, which may have no key (for example the volume of a disk), is
// returned for key "".
func property(v, key string) (string, bool) {
	for i, part := range strings.Split(v, ",") {
		k, val, found := strings.Cut(part, "=")
		if !found {
			if i == 0 && key == "" {
				return part, true
			}
			continue
		}
		if k == key {
			return val, true
		}
	}
	return "", false
}

// setProperty sets key=value in a property string, or removes key when
// value is empty.
func setProperty(v, key, value string) string {
	parts := strings.Split(v, ",")
	out := make([]string, 0, len(parts)+1)
	done := false
	for _, part := range parts {
		k, _, found := strings.Cut(part, "=")
		if found && k == key {
			if value != "" && !done {
				out = append(out, key+"="+value)
				done = true
			}
			continue
		}
		out = append(out, part)
	}
	if !done && value != "" {
		out = append(out, key+"="+value)
	}
	return strings.Join(out, ",")
}

// isCDROM reports whether a drive is a CD-ROM (including "none").
func isCDROM(v string) bool {
	m, _ := property(v, "media")
	return m == "cdrom" || strings.HasPrefix(v, "none,") || v == "none" || v == "cdrom"
}

// isCloudInitDrive reports whether a drive is a Proxmox cloud-init drive.
func isCloudInitDrive(v string) bool {
	vol, _ := property(v, "")
	return strings.HasSuffix(vol, ":cloudinit") || strings.Contains(vol, "-cloudinit")
}

// bootDisk returns the key and value of the boot disk.
func bootDisk(cfg *proxmox.VirtualMachineConfig) (string, string, error) {
	disks := cfg.MergeDisks()
	isDataDisk := func(k string) bool {
		v, ok := disks[k]
		return ok && !isCDROM(v) && !isCloudInitDrive(v)
	}
	// "order=scsi0;ide2;net0"
	if order, ok := property(cfg.Boot, "order"); ok {
		for _, k := range strings.Split(order, ";") {
			if isDataDisk(k) {
				return k, disks[k], nil
			}
		}
	}
	for _, k := range []string{"scsi0", "virtio0", "sata0", "ide0"} {
		if isDataDisk(k) {
			return k, disks[k], nil
		}
	}
	return "", "", fmt.Errorf("the template has no boot disk")
}

// diskSizeBytes parses the size option of a disk ("32G", "2252M", ...).
func diskSizeBytes(v string) (int64, error) {
	s, ok := property(v, "size")
	if !ok || s == "" {
		return 0, fmt.Errorf("disk has no size")
	}
	mult := int64(1)
	switch s[len(s)-1] {
	case 'K', 'k':
		mult = 1 << 10
	case 'M', 'm':
		mult = 1 << 20
	case 'G', 'g':
		mult = 1 << 30
	case 'T', 't':
		mult = 1 << 40
	}
	num := s
	if mult != 1 {
		num = s[:len(s)-1]
	}
	f, err := strconv.ParseFloat(num, 64)
	if err != nil || f < 0 {
		return 0, fmt.Errorf("invalid disk size %q", s)
	}
	return int64(f * float64(mult)), nil
}

// netConfig returns the new value of net0, or "" when nothing changes.
func netConfig(current, bridge string, vlan int, bridgeOverride bool) string {
	if bridge == "" && vlan == 0 {
		return ""
	}
	v := current
	if v == "" {
		if bridge == "" {
			return ""
		}
		v = "virtio"
	}
	if bridge != "" {
		v = setProperty(v, "bridge", bridge)
	}
	switch {
	case vlan > 0:
		v = setProperty(v, "tag", strconv.Itoa(vlan))
	case bridgeOverride:
		v = setProperty(v, "tag", "")
	}
	if v == current {
		return ""
	}
	return v
}

// freeDriveSlot returns the first unused drive slot that can hold a CD-ROM.
func freeDriveSlot(cfg *proxmox.VirtualMachineConfig, exclude map[string]bool) (string, error) {
	disks := cfg.MergeDisks()
	candidates := []string{"ide2", "ide3", "ide0", "ide1"}
	for i := 0; i < 6; i++ {
		candidates = append(candidates, fmt.Sprintf("sata%d", i))
	}
	for _, k := range candidates {
		if _, used := disks[k]; !used && !exclude[k] {
			return k, nil
		}
	}
	return "", fmt.Errorf("no free IDE or SATA slot for the cloud-init drive")
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
