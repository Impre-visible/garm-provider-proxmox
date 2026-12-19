// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package install

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Impre-visible/garm-provider-proxmox/internal/pve"
)

// Paths inside the GARM container.
const (
	ctBinDir         = "/usr/local/bin"
	ctConfigDir      = "/etc/garm"
	ctGARMConfig     = ctConfigDir + "/config.toml"
	ctProviderConfig = ctConfigDir + "/garm-provider-proxmox.toml"
	ctTokenSecret    = ctConfigDir + "/proxmox-token-secret"
	ctCACert         = ctConfigDir + "/pve-root-ca.pem"
	ctAdminPassword  = ctConfigDir + "/admin-password"
	ctWebhookSecrets = ctConfigDir + "/webhook-secrets"
	ctStateDir       = "/var/lib/garm"
	ctUnit           = "/etc/systemd/system/garm.service"
	ctProvider       = ctBinDir + "/garm-provider-proxmox"
	ctGARMCLI        = ctBinDir + "/garm-cli"
)

// ServerTag marks the container that runs GARM.
const ServerTag = "garm-server"

// container is the GARM container.
type container struct {
	vmid     int
	node     string
	hostname string
	ip       string // IPv4 address, without prefix length
	created  bool   // created by this run
}

// pct runs the pct command of the Proxmox host.
func (i *installer) pct(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	return i.env.Exec(ctx, stdin, "pct", args...)
}

// sh runs a shell script in the container, as root.
func (i *installer) sh(ctx context.Context, script string) ([]byte, error) {
	return i.pct(ctx, nil, "exec", strconv.Itoa(i.ct.vmid), "--", "sh", "-c", script)
}

// push copies a local file into the container. The file is written under a
// temporary name, then renamed, so that a running program can be replaced.
func (i *installer) push(ctx context.Context, local, remote, perms, group string) error {
	tmp := filepath.Join(filepath.Dir(remote), "."+filepath.Base(remote)+".new")
	id := strconv.Itoa(i.ct.vmid)
	if _, err := i.pct(ctx, nil, "push", id, local, tmp, "--perms", perms, "--user", "root", "--group", group); err != nil {
		return fmt.Errorf("copying %s into container %s: %w", remote, id, err)
	}
	if _, err := i.pct(ctx, nil, "exec", id, "--", "mv", "-f", tmp, remote); err != nil {
		return fmt.Errorf("copying %s into container %s: %w", remote, id, err)
	}
	return nil
}

// pushData writes data to a file of the container.
func (i *installer) pushData(ctx context.Context, data []byte, remote, perms, group string) error {
	f, err := os.CreateTemp(i.staging, "push-*")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return i.push(ctx, name, remote, perms, group)
}

// exists reports whether a file exists in the container.
func (i *installer) exists(ctx context.Context, path string) (bool, error) {
	out, err := i.sh(ctx, fmt.Sprintf("if [ -e %s ]; then echo yes; else echo no; fi", shellQuote(path)))
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(out)) == "yes", nil
}

// pull copies a file of the container to the host, if it exists.
func (i *installer) pull(ctx context.Context, remote, local string) (bool, error) {
	ok, err := i.exists(ctx, remote)
	if err != nil || !ok {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(local), 0o700); err != nil {
		return false, err
	}
	if _, err := i.pct(ctx, nil, "pull", strconv.Itoa(i.ct.vmid), remote, local); err != nil {
		return false, fmt.Errorf("copying %s out of container %d: %w", remote, i.ct.vmid, err)
	}
	return true, nil
}

// findContainer looks for the container of an earlier run: the one tagged
// ServerTag, or the one named by --ct-vmid.
func (i *installer) findContainer(ctx context.Context) error {
	guests, err := i.api.Guests(ctx)
	if err != nil {
		return err
	}
	var found []pve.Guest
	for _, g := range guests {
		if g.Type == "lxc" && g.HasTag(ServerTag) {
			found = append(found, g)
		}
		if i.o.CTVMID != 0 && g.VMID == i.o.CTVMID {
			if g.Type != "lxc" || !g.HasTag(ServerTag) {
				return fmt.Errorf("VMID %d is already used by another guest: choose another --ct-vmid", g.VMID)
			}
		}
	}
	if i.o.CTVMID != 0 {
		found = slices.DeleteFunc(found, func(g pve.Guest) bool { return g.VMID != i.o.CTVMID })
	}
	switch len(found) {
	case 0:
		return nil
	case 1:
	default:
		var ids []string
		for _, g := range found {
			ids = append(ids, strconv.Itoa(g.VMID))
		}
		return fmt.Errorf("several containers are tagged %s (%s): choose one with --ct-vmid", ServerTag, strings.Join(ids, ", "))
	}
	g := found[0]
	i.ct = &container{vmid: g.VMID, node: g.Node, hostname: g.Name}
	i.ui.Step("GARM container %d (%s) on %s", g.VMID, g.Name, g.Node)
	if g.Node != i.localNode {
		return fmt.Errorf("container %d runs on %s: run install on that node", g.VMID, g.Node)
	}
	if err := i.startContainer(ctx); err != nil {
		return err
	}
	cfg, err := i.api.ContainerConfig(ctx, g.Node, g.VMID)
	if err != nil {
		return err
	}
	if h := cfg["hostname"]; h != "" {
		i.ct.hostname = h
	}
	return nil
}

// startContainer starts the container if it is stopped and waits for its
// IPv4 address.
func (i *installer) startContainer(ctx context.Context) error {
	st, err := i.api.ContainerStatus(ctx, i.ct.node, i.ct.vmid)
	if err != nil {
		return err
	}
	if st != "running" {
		i.ui.Info("starting the container")
		if err := i.api.StartContainer(ctx, i.ct.node, i.ct.vmid); err != nil {
			return err
		}
	}
	return i.waitIP(ctx)
}

var inetRe = regexp.MustCompile(`\binet (\d+\.\d+\.\d+\.\d+)/\d+`)

// waitIP waits until eth0 of the container has an IPv4 address.
func (i *installer) waitIP(ctx context.Context) error {
	deadline := i.env.Now().Add(IPTimeout)
	for {
		out, err := i.pct(ctx, nil, "exec", strconv.Itoa(i.ct.vmid), "--", "ip", "-4", "-o", "addr", "show", "dev", "eth0", "scope", "global")
		if err == nil {
			if m := inetRe.FindSubmatch(out); m != nil {
				i.ct.ip = string(m[1])
				i.ui.Info("address %s", i.ct.ip)
				return nil
			}
		}
		if i.env.Now().After(deadline) {
			if err != nil {
				return fmt.Errorf("container %d has no IPv4 address: %w", i.ct.vmid, err)
			}
			return fmt.Errorf("container %d has no IPv4 address after %s: check its network settings (and the DHCP server)", i.ct.vmid, IPTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(PollInterval):
		}
	}
}

// Timings. Tests shorten them.
var (
	IPTimeout    = 2 * time.Minute
	PollInterval = 2 * time.Second
)

// chooseTemplate returns the newest Debian container template that node
// offers: Debian 13, else Debian 12.
func chooseTemplate(apps []pve.Appliance) (pve.Appliance, error) {
	for _, pkg := range []string{"debian-13-standard", "debian-12-standard"} {
		var best pve.Appliance
		for _, a := range apps {
			if a.Package == pkg && strings.Contains(a.Template, archSuffix()) && (best.Template == "" || versionLess(best.Version, a.Version)) {
				best = a
			}
		}
		if best.Template != "" {
			return best, nil
		}
	}
	return pve.Appliance{}, errors.New("no Debian container template is offered (pveam available): run \"pveam update\" and try again")
}

// versionLess compares versions like "13.1-2" field by field.
func versionLess(a, b string) bool {
	split := func(s string) []int {
		var out []int
		for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == '.' || r == '-' }) {
			n, _ := strconv.Atoi(f)
			out = append(out, n)
		}
		return out
	}
	return slices.Compare(split(a), split(b)) < 0
}

// ensureContainer creates and starts the container when it does not exist.
func (i *installer) ensureContainer(ctx context.Context) error {
	if i.ct != nil {
		return nil
	}
	n := i.newCT
	i.ui.Step("GARM container %d (%s) on %s", n.vmid, n.hostname, i.localNode)

	tmplVol, err := i.ensureCTTemplate(ctx)
	if err != nil {
		return err
	}
	net := "name=eth0,bridge=" + n.bridge
	if n.vlan != 0 {
		net += ",tag=" + strconv.Itoa(n.vlan)
	}
	if n.ip == "dhcp" {
		net += ",ip=dhcp"
	} else {
		net += ",ip=" + n.ip + ",gw=" + n.gateway
	}
	opts := map[string]string{
		"ostemplate":   tmplVol,
		"hostname":     n.hostname,
		"rootfs":       fmt.Sprintf("%s:%d", n.storage, i.o.CTDiskGB),
		"memory":       strconv.Itoa(i.o.CTMemoryMB),
		"swap":         "512",
		"cores":        strconv.Itoa(i.o.CTCores),
		"net0":         net,
		"unprivileged": "1",
		"features":     "nesting=1",
		"onboot":       "1",
		"tags":         ServerTag,
		"description":  "GARM (GitHub Actions Runner Manager) and the GARM Proxmox Provider.\nCreated by garm-provider-proxmox install; run it again to update.",
	}
	if err := i.api.CreateContainer(ctx, i.localNode, n.vmid, opts); err != nil {
		return err
	}
	i.ui.Info("created from %s", tmplVol)
	i.ct = &container{vmid: n.vmid, node: i.localNode, hostname: n.hostname, created: true}
	return i.startContainer(ctx)
}

// ensureCTTemplate downloads the Debian container template if needed and
// returns its volume ID.
func (i *installer) ensureCTTemplate(ctx context.Context) (string, error) {
	apps, err := i.api.Appliances(ctx, i.localNode)
	if err != nil {
		return "", err
	}
	app, err := chooseTemplate(apps)
	if err != nil {
		return "", err
	}
	vols, err := i.api.Volumes(ctx, i.localNode, i.newCT.templateStorage, "vztmpl")
	if err != nil {
		return "", err
	}
	vol := fmt.Sprintf("%s:vztmpl/%s", i.newCT.templateStorage, app.Template)
	if slices.Contains(vols, vol) {
		return vol, nil
	}
	i.ui.Info("downloading the container template %s to %s", app.Template, i.newCT.templateStorage)
	if err := i.api.DownloadAppliance(ctx, i.localNode, i.newCT.templateStorage, app.Template); err != nil {
		return "", err
	}
	return vol, nil
}

// checkIP validates "dhcp" or an IPv4 address with prefix length.
func checkIP(s string) error {
	if s == "dhcp" {
		return nil
	}
	p, err := netip.ParsePrefix(s)
	if err != nil || !p.Addr().Is4() {
		return fmt.Errorf("%q is neither dhcp nor an IPv4 address with its prefix length, like 192.168.1.50/24", s)
	}
	return nil
}

func checkGateway(s string) error {
	a, err := netip.ParseAddr(s)
	if err != nil || !a.Is4() {
		return fmt.Errorf("%q is not an IPv4 address", s)
	}
	return nil
}

// shellQuote quotes s for a POSIX shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// trimOutput returns the first line of command output, trimmed.
func trimOutput(out []byte) string {
	line, _, _ := bytes.Cut(bytes.TrimSpace(out), []byte("\n"))
	return string(line)
}
