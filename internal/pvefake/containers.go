// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package pvefake

import (
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// This file holds the container (LXC) calls used by the install command:
// the appliance list (pveam), container creation and power state.
// Containers live in the same VMID space as VMs, with Type "lxc".

// Appliance is a container template that a node can download.
type Appliance struct {
	Template string // file name, for example debian-13-standard_13.1-2_amd64.tar.zst
	Package  string // for example debian-13-standard
	Version  string
	Section  string
	OS       string
}

// DefaultAppliances is the appliance list of a new fake server.
var DefaultAppliances = []Appliance{
	{Template: "debian-12-standard_12.12-1_amd64.tar.zst", Package: "debian-12-standard", Version: "12.12-1", Section: "system", OS: "debian-12"},
	{Template: "debian-13-standard_13.1-2_amd64.tar.zst", Package: "debian-13-standard", Version: "13.1-2", Section: "system", OS: "debian-13"},
	{Template: "ubuntu-24.04-standard_24.04-2_amd64.tar.zst", Package: "ubuntu-24.04-standard", Version: "24.04-2", Section: "system", OS: "ubuntu-24.04"},
}

var (
	reAplinfo = regexp.MustCompile(`^/nodes/([^/]+)/aplinfo$`)
	reNodeLXC = regexp.MustCompile(`^/nodes/([^/]+)/lxc$`)
	reCT      = regexp.MustCompile(`^/nodes/([^/]+)/lxc/(\d+)(/.*)?$`)
)

// AddContainer adds a container.
func (s *Server) AddContainer(ct VM) {
	ct.Type = "lxc"
	s.AddVM(ct)
}

// serveContainers handles the container calls. It reports whether it
// handled the request.
func (s *Server) serveContainers(w http.ResponseWriter, r *http.Request, path string) bool {
	switch {
	case reAplinfo.MatchString(path):
		node := reAplinfo.FindStringSubmatch(path)[1]
		if r.Method == http.MethodPost {
			s.downloadAppliance(w, r, node)
			return true
		}
		out := []map[string]any{}
		for _, a := range s.Appliances {
			out = append(out, map[string]any{
				"template": a.Template, "package": a.Package, "version": a.Version,
				"section": a.Section, "os": a.OS, "type": "lxc", "architecture": "amd64",
			})
		}
		writeData(w, out)
	case r.Method == http.MethodPost && reNodeLXC.MatchString(path):
		s.createCT(w, r, reNodeLXC.FindStringSubmatch(path)[1])
	case reCT.MatchString(path):
		m := reCT.FindStringSubmatch(path)
		vmid, _ := strconv.Atoi(m[2])
		s.ct(w, r, m[1], vmid, m[3])
	default:
		return false
	}
	return true
}

func (s *Server) downloadAppliance(w http.ResponseWriter, r *http.Request, node string) {
	p, ok := s.params(w, r)
	if !ok {
		return
	}
	if !slices.ContainsFunc(s.Appliances, func(a Appliance) bool { return a.Template == p["template"] }) {
		writeParamErr(w, "template", "no such template")
		return
	}
	st, ok := s.access.storages[p["storage"]]
	if !ok || !slices.Contains(st.Content, "vztmpl") {
		writeParamErr(w, "storage", fmt.Sprintf("storage '%s' does not support container templates", p["storage"]))
		return
	}
	s.volumes[fmt.Sprintf("%s:vztmpl/%s", st.ID, p["template"])] = []byte("fake container template")
	s.newTask(w, node, "download", p["template"], "")
}

func (s *Server) createCT(w http.ResponseWriter, r *http.Request, node string) {
	if _, ok := s.nodes[node]; !ok {
		writeErr(w, http.StatusInternalServerError, "no such node")
		return
	}
	p, ok := s.params(w, r)
	if !ok {
		return
	}
	vmid, err := strconv.Atoi(p["vmid"])
	if err != nil {
		writeParamErr(w, "vmid", "invalid VMID")
		return
	}
	if old, exists := s.vms[vmid]; exists {
		writeErr(w, http.StatusInternalServerError, fmt.Sprintf("CT %d already exists on node '%s'", vmid, old.Node))
		return
	}
	if _, ok := s.volumes[p["ostemplate"]]; !ok {
		writeParamErr(w, "ostemplate", fmt.Sprintf("volume '%s' does not exist", p["ostemplate"]))
		return
	}
	storage, size, _ := strings.Cut(p["rootfs"], ":")
	if _, ok := s.access.storages[storage]; !ok {
		writeParamErr(w, "rootfs", fmt.Sprintf("storage '%s' does not exist", storage))
		return
	}
	cfg := map[string]string{}
	for _, k := range slices.Sorted(maps.Keys(p)) {
		switch k {
		case "vmid", "start", "ostemplate", "password", "ssh-public-keys":
			continue
		case "rootfs":
			cfg[k] = fmt.Sprintf("%s:vm-%d-disk-0,size=%sG", storage, vmid, size)
		default:
			cfg[k] = p[k]
		}
	}
	ct := &VM{VMID: vmid, Node: node, Type: "lxc", Status: "stopped", Config: cfg}
	ct.Publish()
	s.vms[vmid] = ct
	s.newTask(w, node, "vzcreate", strconv.Itoa(vmid), "")
}

func (s *Server) ct(w http.ResponseWriter, r *http.Request, node string, vmid int, sub string) {
	ct, ok := s.vms[vmid]
	if !ok || ct.Node != node || ct.Type != "lxc" {
		writeErr(w, http.StatusInternalServerError, fmt.Sprintf("Configuration file 'nodes/%s/lxc/%d.conf' does not exist", node, vmid))
		return
	}
	switch {
	case sub == "/status/current" && r.Method == http.MethodGet:
		writeData(w, map[string]any{"vmid": vmid, "name": ct.Config["hostname"], "status": ct.Status, "type": "lxc"})
	case sub == "/config" && r.Method == http.MethodGet:
		cfg := map[string]any{"digest": "fake"}
		for k, v := range ct.Config {
			cfg[k] = configValue(k, v)
		}
		writeData(w, cfg)
	case sub == "/status/start" && r.Method == http.MethodPost:
		ct.Status = "running"
		ct.Publish()
		s.newTask(w, node, "vzstart", strconv.Itoa(vmid), "")
	case sub == "/status/stop" && r.Method == http.MethodPost:
		ct.Status = "stopped"
		ct.Publish()
		s.newTask(w, node, "vzstop", strconv.Itoa(vmid), "")
	default:
		writeErr(w, http.StatusNotImplemented, fmt.Sprintf("fake: %s /nodes/%s/lxc/%d%s is not implemented", r.Method, node, vmid, sub))
	}
}
