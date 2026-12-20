// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package setup

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/Impre-visible/garm-provider-proxmox/internal/config"
	"github.com/Impre-visible/garm-provider-proxmox/internal/pve"
)

var identRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.\-_]*$`)

// loadExisting reads the configuration file of a previous run, if any, so
// that its settings become the defaults. It is not validated: a broken
// file is simply rewritten.
func (s *session) loadExisting() error {
	data, err := os.ReadFile(s.file(s.o.ConfigFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading %s: %w", s.o.ConfigFile, err)
	}
	var cfg config.Config
	if _, err := toml.Decode(string(data), &cfg); err != nil {
		s.ui.Warn("%s is not valid TOML (%v): it will be replaced", s.o.ConfigFile, err)
		return nil
	}
	cfg.SetDefaults()
	s.existing = &cfg
	s.ui.Step("Using %s from a previous run for the defaults", s.o.ConfigFile)
	return nil
}

// resolve settles every setting, from the flags, the existing
// configuration, the answers and the defaults, and checks them against
// the cluster.
func (s *session) resolve(ctx context.Context) error {
	ex := s.existing
	if ex == nil {
		ex = &config.Config{}
	}
	var err error

	// Nodes.
	def := strings.Join(s.onlineNodes, ",")
	if len(ex.VM.Nodes) > 0 {
		def = strings.Join(ex.VM.Nodes, ",")
	}
	if len(s.o.Nodes) > 0 {
		def = strings.Join(s.o.Nodes, ",")
	}
	answer, err := s.ui.AskValid("Nodes that run runners (online: "+strings.Join(s.onlineNodes, ", ")+")", def, func(a string) error {
		_, err := s.parseNodes(a)
		return err
	})
	if err != nil {
		return err
	}
	s.nodes, _ = s.parseNodes(answer)

	// VMID range.
	def = s.o.VMIDRange
	if def == "" && ex.VM.VMIDMin > 0 && ex.VM.VMIDMax > 0 {
		def = fmt.Sprintf("%d-%d", ex.VM.VMIDMin, ex.VM.VMIDMax)
	}
	if def == "" {
		if !s.ui.Interactive() {
			return errors.New("--vmid-range is required, for example --vmid-range " + DefaultVMIDRange)
		}
		def = DefaultVMIDRange
	}
	answer, err = s.ui.AskValid("VMID range reserved for GARM (runners and templates)", def, func(a string) error {
		_, _, err := s.checkRange(a)
		return err
	})
	if err != nil {
		return err
	}
	s.vmidMin, s.vmidMax, _ = s.checkRange(answer)
	if s.o.TemplateVMID != 0 && (s.o.TemplateVMID < s.vmidMin || s.o.TemplateVMID > s.vmidMax) {
		return fmt.Errorf("--template-vmid %d is outside the VMID range %d-%d", s.o.TemplateVMID, s.vmidMin, s.vmidMax)
	}

	// Image.
	def = DefaultImage
	if img, ok := imageByTemplate(s.env.Catalog, ex.VM.Template); ok {
		def = img.ID
	}
	if s.o.Image != "" {
		def = s.o.Image
	}
	ids := imageIDs(s.env.Catalog)
	answer, err = s.ui.AskValid("Runner image ("+strings.Join(ids, ", ")+")", def, func(a string) error {
		if _, ok := findImage(s.env.Catalog, a); !ok {
			return fmt.Errorf("unknown image %q (known: %s)", a, strings.Join(ids, ", "))
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.image, _ = findImage(s.env.Catalog, answer)

	s.docker = !s.o.NoDocker
	if s.docker {
		if s.docker, err = s.ui.AskBool("Install Docker in the template?", true); err != nil {
			return err
		}
	}

	if err := s.resolveDiskStorage(); err != nil {
		return err
	}
	if err := s.resolveNetwork(ctx, ex); err != nil {
		return err
	}

	// Pool, user and ISO storage are flags only: the defaults suit nearly
	// everyone.
	s.pool = firstNonEmpty(s.o.Pool, ex.VM.Pool, DefaultPool)
	if !identRe.MatchString(s.pool) {
		return fmt.Errorf("invalid pool name %q", s.pool)
	}
	s.user = s.o.User
	if s.user == "" && ex.Proxmox.TokenID != "" {
		s.user, _, _ = strings.Cut(ex.Proxmox.TokenID, "!")
	}
	if s.user == "" {
		s.user = DefaultUser
	}
	if !regexp.MustCompile(`^[^\s@!:]+@[A-Za-z][A-Za-z0-9.\-_]+$`).MatchString(s.user) {
		return fmt.Errorf("invalid user %q: use name@realm, for example %s", s.user, DefaultUser)
	}
	s.isoStorage = firstNonEmpty(s.o.ISOStorage, DefaultISOStorage)
	if !identRe.MatchString(s.isoStorage) {
		return fmt.Errorf("invalid storage name %q", s.isoStorage)
	}
	s.isoPath = s.o.ISOStoragePath
	if s.isoPath == "" {
		s.isoPath = DefaultISOStoragePath
		if s.isoStorage != DefaultISOStorage {
			s.isoPath = filepath.Join("/var/lib/vz", s.isoStorage)
		}
	}
	if !filepath.IsAbs(s.isoPath) {
		return fmt.Errorf("--iso-storage-path must be absolute, not %q", s.isoPath)
	}

	// API URL for the provider.
	def = firstNonEmpty(s.o.ProviderAPIURL, ex.Proxmox.APIURL, s.defaultProviderURL())
	answer, err = s.ui.AskValid("Proxmox VE API URL that GARM will use", def, func(a string) error {
		_, err := config.NormalizeAPIURL(a)
		return err
	})
	if err != nil {
		return err
	}
	s.providerURL, _ = config.NormalizeAPIURL(answer)
	return nil
}

func (s *session) parseNodes(answer string) ([]string, error) {
	var out []string
	for _, n := range strings.FieldsFunc(answer, func(r rune) bool { return r == ',' || r == ' ' }) {
		if !slices.Contains(s.onlineNodes, n) {
			return nil, fmt.Errorf("%q is not an online node (online: %s)", n, strings.Join(s.onlineNodes, ", "))
		}
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("choose at least one node")
	}
	return out, nil
}

// checkRange parses "min-max" and refuses a range that holds guests GARM
// did not create: init and the provider must never touch them.
func (s *session) checkRange(answer string) (int, int, error) {
	lo, hi, ok := strings.Cut(strings.ReplaceAll(answer, " ", ""), "-")
	vmin, err1 := strconv.Atoi(lo)
	vmax, err2 := strconv.Atoi(hi)
	if !ok || err1 != nil || err2 != nil {
		return 0, 0, fmt.Errorf("invalid VMID range %q: write it like %s", answer, DefaultVMIDRange)
	}
	if vmin < 100 || vmax > 999999999 || vmin > vmax {
		return 0, 0, fmt.Errorf("invalid VMID range %q: VMIDs go from 100 to 999999999, lowest first", answer)
	}
	if vmax-vmin < 1 {
		return 0, 0, errors.New("the VMID range needs at least two VMIDs (a template and a runner)")
	}
	var foreign []string
	for _, g := range s.guests {
		if g.VMID < vmin || g.VMID > vmax || isGARMGuest(g) {
			continue
		}
		foreign = append(foreign, fmt.Sprintf("%d (%s %q on %s)", g.VMID, guestKind(g), g.Name, g.Node))
	}
	if len(foreign) > 0 {
		if len(foreign) > 5 {
			foreign = append(foreign[:5], fmt.Sprintf("and %d more", len(foreign)-5))
		}
		return 0, 0, fmt.Errorf("VMIDs %d-%d are already used by guests that GARM did not create: %s. Choose a free range",
			vmin, vmax, strings.Join(foreign, ", "))
	}
	return vmin, vmax, nil
}

// isGARMGuest reports whether a guest was created by GARM: a runner (tagged
// with a controller) or a template built by init.
func isGARMGuest(g pve.Guest) bool {
	if g.HasTag(templateTag) {
		return true
	}
	for _, t := range g.Tags {
		if strings.HasPrefix(strings.ToLower(t), "garm-ctrl-") {
			return true
		}
	}
	return false
}

func guestKind(g pve.Guest) string {
	if g.Type == "lxc" {
		return "container"
	}
	if g.Template {
		return "template"
	}
	return "VM"
}

// resolveDiskStorage picks the storage of the template disk. Linked clones
// of runners live on it too.
func (s *session) resolveDiskStorage() error {
	var candidates []string
	for _, st := range s.storages {
		if !slices.Contains(st.Content, "images") || !canCreateDisks(st.Type) {
			continue
		}
		onAll := true
		for _, n := range s.nodes {
			onAll = onAll && st.AvailableOn(n)
		}
		if onAll {
			candidates = append(candidates, st.ID)
		}
	}
	if len(candidates) == 0 {
		return fmt.Errorf("no storage for VM disks (content \"Disk image\") exists on %s", strings.Join(s.nodes, ", "))
	}
	def := candidates[0]
	for _, pref := range []string{"local-zfs", "local-lvm", s.existingTemplateStorage(), s.o.DiskStorage} {
		if slices.Contains(candidates, pref) {
			def = pref
		}
	}
	if s.o.DiskStorage != "" {
		def = s.o.DiskStorage
	}
	answer, err := s.ui.AskValid("Storage for the template and runner disks ("+strings.Join(candidates, ", ")+")", def, func(a string) error {
		if !slices.Contains(candidates, a) {
			return fmt.Errorf("storage %q cannot hold VM disks on %s (choices: %s)", a, strings.Join(s.nodes, ", "), strings.Join(candidates, ", "))
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.diskStorage, _ = s.storage(answer)
	return nil
}

// canCreateDisks reports whether init can create the template disk on a
// storage of this type. iSCSI and NVMe over Fabrics storages only give
// access to existing LUNs.
func canCreateDisks(storageType string) bool {
	switch storageType {
	case "iscsi", "iscsidirect", "nvmeof":
		return false
	}
	return true
}

// linkedClones reports whether a storage type can hold linked clones of a
// template, as in pve-storage (volume_has_feature "clone" on a base
// volume). LVM cannot. Storage plugins that are not listed get full
// clones, which work everywhere.
func linkedClones(storageType string) bool {
	switch storageType {
	case "dir", "nfs", "cifs", "glusterfs", "btrfs", "lvmthin", "zfspool", "zfs", "rbd":
		return true
	}
	return false
}

// existingTemplateStorage returns the storage of the template disk built by
// an earlier run, if any.
func (s *session) existingTemplateStorage() string {
	if s.existing == nil {
		return ""
	}
	for _, g := range s.guests {
		if g.Name == s.existing.VM.Template && g.Template && g.HasTag(templateTag) {
			vm, err := s.api.VM(context.Background(), g.Node, g.VMID)
			if err != nil || vm.Config == nil {
				return ""
			}
			for _, d := range vm.Config.MergeDisks() {
				if d != "" && !strings.Contains(d, "media=cdrom") {
					st, _, _ := strings.Cut(d, ":")
					return st
				}
			}
		}
	}
	return ""
}

// resolveNetwork picks the bridge and VLAN of the runners. The bridge must
// exist on every node.
func (s *session) resolveNetwork(ctx context.Context, ex *config.Config) error {
	var common []string
	zones := map[string]string{}
	for i, n := range s.nodes {
		bridges, err := s.api.Bridges(ctx, n)
		if err != nil {
			return err
		}
		var names []string
		for _, b := range bridges {
			names = append(names, b.Name)
			zones[b.Name] = b.Zone
		}
		if i == 0 {
			common = names
		} else {
			common = slices.DeleteFunc(common, func(b string) bool { return !slices.Contains(names, b) })
		}
	}
	if len(common) == 0 {
		return fmt.Errorf("no network bridge exists on every node (%s)", strings.Join(s.nodes, ", "))
	}
	def := common[0]
	if slices.Contains(common, "vmbr0") {
		def = "vmbr0"
	}
	def = firstNonEmpty(s.o.Bridge, ex.VM.Bridge, def)
	answer, err := s.ui.AskValid("Network bridge of the runners ("+strings.Join(common, ", ")+")", def, func(a string) error {
		if !slices.Contains(common, a) {
			return fmt.Errorf("bridge %q does not exist on every node (choices: %s)", a, strings.Join(common, ", "))
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.bridge = answer
	s.bridgeZone = zones[answer]

	vlan := ex.VM.VLAN
	if s.o.VLAN != 0 {
		vlan = s.o.VLAN
	}
	answer, err = s.ui.AskValid("VLAN tag of the runners (0 for none)", strconv.Itoa(vlan), func(a string) error {
		v, err := strconv.Atoi(a)
		if err != nil || v < 0 || v > 4094 {
			return errors.New("the VLAN tag is a number from 0 to 4094")
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.vlan, _ = strconv.Atoi(answer)
	return nil
}

// defaultProviderURL is the API URL that GARM should use: in local mode the
// cluster address of this node, else the URL init connected to.
func (s *session) defaultProviderURL() string {
	if !s.local {
		return s.adminURL
	}
	// A trusted custom certificate (for example from ACME) is issued for a
	// host name: use it, the IP address would not match.
	if name := trustedHostName(s.env.PVEDir); name != "" {
		return "https://" + net.JoinHostPort(name, apiPort(s.adminURL))
	}
	for _, n := range s.clusterNodes {
		if n.Local && n.IP != "" {
			return "https://" + net.JoinHostPort(n.IP, apiPort(s.adminURL))
		}
	}
	return s.adminURL
}

func apiPort(rawURL string) string {
	if u, err := url.Parse(rawURL); err == nil && u.Port() != "" {
		return u.Port()
	}
	return "8006"
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// confirm shows the plan and asks for a go-ahead.
func (s *session) confirm() error {
	s.plan()
	if s.o.Yes {
		return nil
	}
	if !s.ui.Interactive() {
		return errors.New("add --yes to run init without a terminal")
	}
	ok, err := s.ui.AskBool("Proceed?", true)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("canceled")
	}
	return nil
}

// plan shows what init will do.
func (s *session) plan() {
	s.ui.Step("Plan")
	s.ui.Info("Nodes:            %s", strings.Join(s.nodes, ", "))
	s.ui.Info("VMID range:       %d-%d", s.vmidMin, s.vmidMax)
	docker := "with Docker"
	if !s.docker {
		docker = "without Docker"
	}
	s.ui.Info("Template:         %s from %s, %s, on %s", s.image.Template, s.image.Name, docker, s.diskStorage.ID)
	if !linkedClones(s.diskStorage.Type) {
		s.ui.Info("Runner disks:     full copies: %s (%s) cannot hold linked clones", s.diskStorage.ID, s.diskStorage.Type)
	}
	net := s.bridge
	if s.vlan != 0 {
		net += fmt.Sprintf(" (VLAN %d)", s.vlan)
	}
	s.ui.Info("Network:          %s", net)
	s.ui.Info("Pool:             %s", s.pool)
	s.ui.Info("User and token:   %s!%s", s.user, DefaultTokenName)
	s.ui.Info("ISO storage:      %s (%s)", s.isoStorage, s.isoPath)
	s.ui.Info("Provider API URL: %s", strings.TrimSuffix(s.providerURL, "/api2/json"))
	s.ui.Info("Config file:      %s", s.o.ConfigFile)
}
