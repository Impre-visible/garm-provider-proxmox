// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

// Package pvefake is an in-memory fake of the parts of the Proxmox VE API
// that garm-provider-proxmox uses. Tests run against it so that CI never
// needs a real Proxmox VE host.
package pvefake

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// Node is a fake cluster node.
type Node struct {
	Name   string
	Online bool
	Mem    uint64
	MaxMem uint64
	// IP is the cluster address reported by /cluster/status.
	IP string
	// Bridges are the network bridges of the node. Nil means "vmbr0".
	Bridges []string
}

// VM is a fake VM, template or container.
type VM struct {
	VMID int
	Node string
	// Type is "qemu" (or empty) for a VM, "lxc" for a container.
	Type     string
	Status   string // "running" or "stopped"
	Template bool
	Pool     string
	Lock     string
	// Hidden VMs exist (their VMID is taken) but do not show up in
	// /cluster/resources, like guests the API token has no access to.
	Hidden bool
	// Config holds the raw configuration keys, for example "name",
	// "tags", "scsi0" or "net0".
	Config map[string]string
	// AgentAddresses are returned by the guest agent. Nil means the agent
	// is not running.
	AgentAddresses []string
	// AgentFiles are the files the guest agent can read. Nil means the
	// agent is not running.
	AgentFiles map[string]string
	// PowerOffAfterPolls makes a running VM stop by itself after this many
	// status requests, like a guest that shuts down. 0 disables it.
	PowerOffAfterPolls int

	// stats is what /cluster/resources reports as name, status and
	// template flag. Like pvestatd on a real node, the fake only updates it
	// in PublishStats: VMs created by a clone have none until then.
	stats *vmStats
}

type vmStats struct {
	name     string
	status   string
	template bool
}

// Publish updates the name, status and template flag that /cluster/resources
// reports for this VM, like pvestatd does. A BootHook may call it.
func (vm *VM) Publish() {
	name := vm.Config["name"]
	if vm.Type == "lxc" {
		name = vm.Config["hostname"]
	}
	if name == "" {
		name = fmt.Sprintf("VM %d", vm.VMID)
	}
	vm.stats = &vmStats{name: name, status: vm.Status, template: vm.Template}
}

// Server is a fake Proxmox VE API server. Its exported fields may be changed
// by tests between requests while holding no lock; the server only reads
// them while handling a request under its own lock.
type Server struct {
	*httptest.Server

	TokenID     string
	TokenSecret string
	Version     string

	mu      sync.Mutex
	nodes   map[string]*Node
	vms     map[int]*VM
	volumes map[string][]byte // volid -> content
	tasks   map[string]string // upid -> exit status
	upidSeq atomic.Int64
	macSeq  atomic.Int64
	log     []string
	access  accessState

	// Failure injection. Each hook may return an error message, which makes
	// the matching operation fail. Hooks run under the server lock.
	CloneHook  func(src, newID int) (apiErr string, taskErr string)
	StartHook  func(vmid int) (taskErr string)
	UploadHook func(filename string) (apiErr string)
	// BootHook runs under the server lock after a VM starts. It may change
	// the VM, for example to make it power off by itself.
	BootHook func(vm *VM)
	// DownloadHook, when it returns data, replaces the download of url and
	// its checksum check. Manual dry runs use it to avoid large downloads.
	DownloadHook func(url string) []byte
	// AfterRequest runs under the server lock after each request, with the
	// request and every VM. Tests use it to check a state at every step.
	AfterRequest func(request string, vms map[int]*VM)
	// Appliances are the container templates that nodes can download.
	Appliances []Appliance
}

// New starts a fake server with one node named node.
func New(tokenID, tokenSecret string, nodes ...string) *Server {
	s := &Server{
		TokenID:     tokenID,
		TokenSecret: tokenSecret,
		Version:     "9.1.2",
		nodes:       map[string]*Node{},
		vms:         map[int]*VM{},
		volumes:     map[string][]byte{},
		tasks:       map[string]string{},
		access:      newAccessState(),
		Appliances:  slices.Clone(DefaultAppliances),
	}
	for i, n := range nodes {
		s.nodes[n] = &Node{Name: n, Online: true, Mem: 8 << 30, MaxMem: 64 << 30, IP: fmt.Sprintf("192.0.2.%d", 10+i)}
	}
	s.Server = httptest.NewUnstartedServer(http.HandlerFunc(s.serve))
	// Clients that refuse the self-signed certificate are expected.
	s.Config.ErrorLog = log.New(io.Discard, "", 0)
	s.StartTLS()
	return s
}

// URL returns the API base URL.
func (s *Server) APIURL() string { return s.URL + "/api2/json" }

// AddNode adds or replaces a node.
func (s *Server) AddNode(n Node) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nodes[n.Name] = &n
}

// AddVM adds or replaces a VM.
func (s *Server) AddVM(vm VM) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if vm.Config == nil {
		vm.Config = map[string]string{}
	}
	if vm.Status == "" {
		vm.Status = "stopped"
	}
	if vm.Template {
		vm.Config["template"] = "1"
	}
	vm.Publish()
	s.vms[vm.VMID] = &vm
}

// PublishStats updates the name, status and template flag that
// /cluster/resources reports for every VM, like pvestatd does about every
// 10 seconds on a real node.
func (s *Server) PublishStats() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, vm := range s.vms {
		vm.Publish()
	}
}

// GetVM returns a copy of a VM, or false.
func (s *Server) GetVM(vmid int) (VM, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	vm, ok := s.vms[vmid]
	if !ok {
		return VM{}, false
	}
	c := *vm
	c.Config = maps.Clone(vm.Config)
	return c, true
}

// SetVM changes a VM with fn under the server lock.
func (s *Server) SetVM(vmid int, fn func(*VM)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if vm, ok := s.vms[vmid]; ok {
		fn(vm)
	}
}

// VMIDs returns the sorted VMIDs of all VMs.
func (s *Server) VMIDs() []int {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := slices.Collect(maps.Keys(s.vms))
	sort.Ints(ids)
	return ids
}

// Volumes returns the IDs of the stored volumes (uploaded ISOs).
func (s *Server) Volumes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := slices.Collect(maps.Keys(s.volumes))
	sort.Strings(ids)
	return ids
}

// Volume returns the content of a volume.
func (s *Server) Volume(volid string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.volumes[volid]
	return v, ok
}

// AddVolume stores a volume.
func (s *Server) AddVolume(volid string, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.volumes[volid] = data
}

// Requests returns the "METHOD /path" of every request received so far.
func (s *Server) Requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.log)
}

var (
	reVM      = regexp.MustCompile(`^/nodes/([^/]+)/qemu/(\d+)(/.*)?$`)
	reStorage = regexp.MustCompile(`^/nodes/([^/]+)/storage/([^/]+)/(upload|download-url|content|content/(.+))$`)
	reTask    = regexp.MustCompile(`^/nodes/([^/]+)/tasks/([^/]+)/status$`)
)

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.EscapedPath(), "/api2/json")
	path, _ = url.PathUnescape(path)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.log = append(s.log, r.Method+" "+path)
	if s.AfterRequest != nil {
		defer s.AfterRequest(r.Method+" "+path, s.vms)
	}

	if r.Method == http.MethodPost && path == "/access/ticket" {
		s.ticket(w, r)
		return
	}
	if !s.authenticated(r) {
		writeErr(w, http.StatusUnauthorized, "authentication failure")
		return
	}

	if s.serveAdmin(w, r, path) || s.serveContainers(w, r, path) {
		return
	}

	switch {
	case r.Method == http.MethodGet && path == "/version":
		writeData(w, map[string]string{"version": s.Version, "release": majorMinor(s.Version), "repoid": "fake"})
	case r.Method == http.MethodGet && path == "/cluster/resources":
		s.resources(w, r)
	case r.Method == http.MethodGet && path == "/cluster/nextid":
		s.nextID(w, r)
	case r.Method == http.MethodGet && path == "/nodes":
		s.listNodes(w)
	case reTask.MatchString(path):
		m := reTask.FindStringSubmatch(path)
		s.taskStatus(w, m[1], m[2])
	case reStorage.MatchString(path):
		m := reStorage.FindStringSubmatch(path)
		s.storage(w, r, m[1], m[2], m[3], m[4])
	case reVM.MatchString(path):
		m := reVM.FindStringSubmatch(path)
		vmid, _ := strconv.Atoi(m[2])
		s.vm(w, r, m[1], vmid, m[3])
	default:
		writeErr(w, http.StatusNotImplemented, fmt.Sprintf("fake: %s %s is not implemented", r.Method, path))
	}
}

func (s *Server) resources(w http.ResponseWriter, r *http.Request) {
	if t := r.URL.Query().Get("type"); t != "" && t != "vm" {
		writeErr(w, http.StatusNotImplemented, "fake: only type=vm is implemented")
		return
	}
	out := []map[string]any{}
	for _, id := range sortedVMIDs(s.vms) {
		vm := s.vms[id]
		if vm.Hidden {
			continue
		}
		typ := "qemu"
		if vm.Type == "lxc" {
			typ = "lxc"
		}
		e := map[string]any{
			"id":     fmt.Sprintf("%s/%d", typ, vm.VMID),
			"type":   typ,
			"vmid":   vm.VMID,
			"node":   vm.Node,
			"status": "unknown",
		}
		if vm.stats != nil {
			e["name"] = vm.stats.name
			e["status"] = vm.stats.status
			e["template"] = boolInt(vm.stats.template)
		}
		if t := vm.Config["tags"]; t != "" {
			e["tags"] = t
		}
		if vm.Pool != "" {
			e["pool"] = vm.Pool
		}
		out = append(out, e)
	}
	writeData(w, out)
}

func (s *Server) nextID(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("vmid")
	if q == "" {
		id := 100
		for s.vms[id] != nil {
			id++
		}
		writeData(w, strconv.Itoa(id))
		return
	}
	id, err := strconv.Atoi(q)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid vmid")
		return
	}
	if _, ok := s.vms[id]; ok {
		writeParamErr(w, "vmid", fmt.Sprintf("VM %d already exists", id))
		return
	}
	writeData(w, strconv.Itoa(id))
}

func (s *Server) listNodes(w http.ResponseWriter) {
	out := []map[string]any{}
	names := slices.Collect(maps.Keys(s.nodes))
	sort.Strings(names)
	for _, name := range names {
		n := s.nodes[name]
		status := "offline"
		if n.Online {
			status = "online"
		}
		out = append(out, map[string]any{
			"node": n.Name, "id": "node/" + n.Name, "type": "node",
			"status": status, "mem": n.Mem, "maxmem": n.MaxMem,
		})
	}
	writeData(w, out)
}

func (s *Server) taskStatus(w http.ResponseWriter, node, upid string) {
	exit, ok := s.tasks[upid]
	if !ok {
		writeParamErr(w, "upid", "no such task")
		return
	}
	writeData(w, map[string]any{
		"upid": upid, "node": node, "status": "stopped", "exitstatus": exit,
	})
}

// newTask records a finished task and writes its UPID.
func (s *Server) newTask(w http.ResponseWriter, node, typ, id, exit string) {
	seq := s.upidSeq.Add(1)
	// PVE escapes ":" in task IDs; also drop "/" so the UPID is one path
	// segment.
	id = strings.NewReplacer(":", `\x3A`, "/", "_").Replace(id)
	upid := fmt.Sprintf("UPID:%s:%08X:%08X:%08X:%s:%s:%s:", node, seq, seq, seq, typ, id, s.TokenID)
	if exit == "" {
		exit = "OK"
	}
	s.tasks[upid] = exit
	writeData(w, upid)
}

func (s *Server) vm(w http.ResponseWriter, r *http.Request, node string, vmid int, sub string) {
	vm, ok := s.vms[vmid]
	if sub == "/clone" && r.Method == http.MethodPost {
		if !ok || vm.Node != node || vm.Type == "lxc" {
			writeNoConfig(w, node, vmid)
			return
		}
		s.clone(w, r, vm)
		return
	}
	if !ok || vm.Node != node || vm.Type == "lxc" {
		writeNoConfig(w, node, vmid)
		return
	}

	switch {
	case sub == "" && r.Method == http.MethodDelete:
		if vm.Status == "running" {
			s.newTask(w, node, "qmdestroy", strconv.Itoa(vmid), "VM is running")
			return
		}
		if vm.Template {
			base := fmt.Sprintf(":base-%d-", vmid)
			for _, other := range s.vms {
				for k, v := range other.Config {
					if other.VMID != vmid && isDiskKey(k) && strings.Contains(v, base) {
						s.newTask(w, node, "qmdestroy", strconv.Itoa(vmid),
							fmt.Sprintf("base volume 'base-%d-disk-0' is still in use by linked cloned", vmid))
						return
					}
				}
			}
		}
		delete(s.vms, vmid)
		s.newTask(w, node, "qmdestroy", strconv.Itoa(vmid), "")
	case sub == "/status/current" && r.Method == http.MethodGet:
		if vm.Status == "running" && vm.PowerOffAfterPolls > 0 {
			vm.PowerOffAfterPolls--
			if vm.PowerOffAfterPolls == 0 {
				vm.Status = "stopped"
			}
		}
		writeData(w, map[string]any{
			"vmid": vmid, "name": vm.Config["name"], "status": vm.Status,
			"qmpstatus": vm.Status, "lock": vm.Lock, "tags": vm.Config["tags"],
			"template": boolInt(vm.Template),
		})
	case sub == "/config" && r.Method == http.MethodGet:
		cfg := map[string]any{"digest": "fake"}
		for k, v := range vm.Config {
			cfg[k] = configValue(k, v)
		}
		if vm.Template {
			cfg["template"] = 1
		}
		writeData(w, cfg)
	case sub == "/config" && (r.Method == http.MethodPut || r.Method == http.MethodPost):
		params, err := readParams(r)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if vm.Lock != "" {
			writeErr(w, http.StatusInternalServerError, fmt.Sprintf("VM is locked (%s)", vm.Lock))
			return
		}
		for k, v := range params {
			if mac := netMAC(v); netKeyRe.MatchString(k) && mac != "" && !unicastMACRe.MatchString(mac) {
				writeErr(w, http.StatusBadRequest, fmt.Sprintf("%s: invalid format - value does not look like a valid unicast MAC address", k))
				return
			}
		}
		for _, k := range strings.Split(params["delete"], ",") {
			if k != "" {
				delete(vm.Config, strings.TrimSpace(k))
			}
		}
		delete(params, "delete")
		for k, v := range params {
			vm.Config[k] = v
		}
		if r.Method == http.MethodPost {
			s.newTask(w, node, "qmconfig", strconv.Itoa(vmid), "")
			return
		}
		writeData(w, nil)
	case sub == "/resize" && r.Method == http.MethodPut:
		params, err := readParams(r)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		disk, size := params["disk"], params["size"]
		cur, ok := vm.Config[disk]
		if !ok {
			writeErr(w, http.StatusInternalServerError, fmt.Sprintf("disk '%s' does not exist", disk))
			return
		}
		vm.Config[disk] = setOption(cur, "size", size)
		s.newTask(w, node, "resize", strconv.Itoa(vmid), "")
	case sub == "/status/start" && r.Method == http.MethodPost:
		exit := ""
		if s.StartHook != nil {
			exit = s.StartHook(vmid)
		}
		if exit == "" {
			vm.Status = "running"
			if s.BootHook != nil {
				s.BootHook(vm)
			}
		}
		s.newTask(w, node, "qmstart", strconv.Itoa(vmid), exit)
	case (sub == "/status/stop" || sub == "/status/shutdown") && r.Method == http.MethodPost:
		vm.Status = "stopped"
		s.newTask(w, node, "qmstop", strconv.Itoa(vmid), "")
	case sub == "/template" && r.Method == http.MethodPost:
		s.template(w, vm)
	case sub == "/agent/file-read" && r.Method == http.MethodGet:
		content, ok := vm.AgentFiles[r.URL.Query().Get("file")]
		switch {
		case vm.Status != "running" || vm.AgentFiles == nil:
			writeErr(w, http.StatusInternalServerError, "QEMU guest agent is not running")
		case !ok:
			writeErr(w, http.StatusInternalServerError, "guest-file-open failed: No such file or directory")
		default:
			writeData(w, map[string]any{"content": content})
		}
	case sub == "/agent/network-get-interfaces" && r.Method == http.MethodGet:
		if vm.Status != "running" || vm.AgentAddresses == nil {
			writeErr(w, http.StatusInternalServerError, "QEMU guest agent is not running")
			return
		}
		ips := []map[string]any{{"ip-address": "127.0.0.1", "ip-address-type": "ipv4", "prefix": 8}}
		for _, a := range vm.AgentAddresses {
			typ := "ipv4"
			if strings.Contains(a, ":") {
				typ = "ipv6"
			}
			ips = append(ips, map[string]any{"ip-address": a, "ip-address-type": typ, "prefix": 24})
		}
		writeData(w, map[string]any{"result": []map[string]any{
			{"name": "eth0", "hardware-address": "bc:24:11:00:00:01", "ip-addresses": ips},
		}})
	default:
		writeErr(w, http.StatusNotImplemented, fmt.Sprintf("fake: %s qemu%s is not implemented", r.Method, sub))
	}
}

func (s *Server) clone(w http.ResponseWriter, r *http.Request, src *VM) {
	params, err := readParams(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	newID, err := strconv.Atoi(params["newid"])
	if err != nil {
		writeParamErr(w, "newid", "invalid VMID")
		return
	}
	if s.CloneHook != nil {
		apiErr, taskErr := s.CloneHook(src.VMID, newID)
		if apiErr != "" {
			writeErr(w, http.StatusInternalServerError, apiErr)
			return
		}
		if taskErr != "" {
			s.newTask(w, src.Node, "qmclone", strconv.Itoa(src.VMID), taskErr)
			return
		}
	}
	if _, ok := s.vms[newID]; ok {
		writeErr(w, http.StatusInternalServerError, fmt.Sprintf("unable to create VM %d: config file already exists", newID))
		return
	}
	full := isTrue(params["full"]) || !src.Template
	target := src.Node
	if t := params["target"]; t != "" {
		if _, ok := s.nodes[t]; !ok {
			writeParamErr(w, "target", "no such cluster node '"+t+"'")
			return
		}
		target = t
	}
	if params["storage"] != "" && !full {
		writeErr(w, http.StatusInternalServerError, "parameter 'storage' not allowed for linked clones")
		return
	}
	if !full {
		// Like qemu-server, refuse before creating anything.
		for _, k := range slices.Sorted(maps.Keys(src.Config)) {
			v := src.Config[k]
			if !isDiskKey(k) || strings.Contains(v, "media=cdrom") {
				continue
			}
			volid, _, _ := strings.Cut(v, ",")
			storeID, _, _ := strings.Cut(volid, ":")
			if st, ok := s.access.storages[storeID]; ok && !linkedCloneTypes[st.Type] {
				writeErr(w, http.StatusInternalServerError,
					fmt.Sprintf("Linked clone feature is not supported for '%s' (%s)", volid, k))
				return
			}
		}
	}
	cfg := map[string]string{}
	for k, v := range src.Config {
		if k == "template" || k == "digest" {
			continue
		}
		if isDiskKey(k) && !strings.Contains(v, "media=cdrom") {
			v = cloneDisk(v, src.VMID, newID, params["storage"], full)
		}
		if netKeyRe.MatchString(k) {
			// Proxmox gives every clone new MAC addresses.
			n := s.macSeq.Add(1) & 0xFFFFFF
			v = setNetMAC(v, fmt.Sprintf("BC:24:11:%02X:%02X:%02X", n>>16, n>>8&0xFF, n&0xFF))
		}
		cfg[k] = v
	}
	if n := params["name"]; n != "" {
		cfg["name"] = n
	}
	if d := params["description"]; d != "" {
		cfg["description"] = d
	}
	s.vms[newID] = &VM{
		VMID:   newID,
		Node:   target,
		Status: "stopped",
		Pool:   params["pool"],
		Config: cfg,
	}
	s.newTask(w, src.Node, "qmclone", strconv.Itoa(src.VMID), "")
}

func (s *Server) storage(w http.ResponseWriter, r *http.Request, node, storage, op, volid string) {
	if _, ok := s.nodes[node]; !ok {
		writeErr(w, http.StatusInternalServerError, "no such node")
		return
	}
	switch {
	case op == "upload" && r.Method == http.MethodPost:
		content, filename, data, err := readUpload(r)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		if content != "iso" {
			writeParamErr(w, "content", "unsupported content type")
			return
		}
		if s.UploadHook != nil {
			if msg := s.UploadHook(filename); msg != "" {
				writeErr(w, http.StatusInternalServerError, msg)
				return
			}
		}
		s.volumes[storage+":iso/"+filename] = data
		s.newTask(w, node, "imgcopy", "", "")
	case op == "download-url" && r.Method == http.MethodPost:
		s.downloadURL(w, r, node, storage)
	case op == "content" && r.Method == http.MethodGet:
		out := []map[string]any{}
		volids := make([]string, 0, len(s.volumes))
		for volid := range s.volumes {
			volids = append(volids, volid)
		}
		sort.Strings(volids)
		want := r.URL.Query().Get("content")
		for _, volid := range volids {
			if !strings.HasPrefix(volid, storage+":") {
				continue
			}
			content, _, _ := strings.Cut(strings.TrimPrefix(volid, storage+":"), "/")
			if want == "" || want == content {
				out = append(out, map[string]any{"volid": volid, "content": content, "size": len(s.volumes[volid])})
			}
		}
		writeData(w, out)
	case strings.HasPrefix(op, "content/") && r.Method == http.MethodDelete:
		if _, ok := s.volumes[volid]; !ok {
			writeErr(w, http.StatusInternalServerError, fmt.Sprintf("volume '%s' does not exist", volid))
			return
		}
		delete(s.volumes, volid)
		s.newTask(w, node, "imgdel", volid, "")
	default:
		writeErr(w, http.StatusNotImplemented, "fake: storage operation not implemented")
	}
}

// readParams reads JSON, form or query parameters as strings.
func readParams(r *http.Request) (map[string]string, error) {
	out := map[string]string{}
	for k, v := range r.URL.Query() {
		out[k] = v[0]
	}
	if r.Body == nil {
		return out, nil
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	if len(body) == 0 {
		return out, nil
	}
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if ct == "application/json" {
		var raw map[string]any
		if err := json.Unmarshal(body, &raw); err != nil {
			return nil, fmt.Errorf("invalid JSON body: %w", err)
		}
		for k, v := range raw {
			switch t := v.(type) {
			case string:
				out[k] = t
			case bool:
				out[k] = strconv.Itoa(boolInt(t))
			case float64:
				out[k] = strconv.FormatFloat(t, 'f', -1, 64)
			case nil:
			default:
				b, _ := json.Marshal(t)
				out[k] = string(b)
			}
		}
		return out, nil
	}
	vals, err := url.ParseQuery(string(body))
	if err != nil {
		return nil, err
	}
	for k, v := range vals {
		out[k] = v[0]
	}
	return out, nil
}

func readUpload(r *http.Request) (content, filename string, data []byte, err error) {
	_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return "", "", nil, err
	}
	mr := multipart.NewReader(r.Body, params["boundary"])
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", "", nil, err
		}
		b, err := io.ReadAll(part)
		if err != nil {
			return "", "", nil, err
		}
		switch part.FormName() {
		case "content":
			content = string(b)
		case "filename":
			filename = part.FileName()
			data = b
		}
	}
	if filename == "" {
		return "", "", nil, fmt.Errorf("missing file")
	}
	return content, filename, data, nil
}

func writeData(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"data": v})
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"data": nil, "message": msg + "\n"})
}

func writeParamErr(w http.ResponseWriter, param, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]any{"data": nil, "errors": map[string]string{param: msg}})
}

func writeNoConfig(w http.ResponseWriter, node string, vmid int) {
	writeErr(w, http.StatusInternalServerError,
		fmt.Sprintf("Configuration file 'nodes/%s/qemu-server/%d.conf' does not exist", node, vmid))
}

// linkedCloneTypes are the storage types that can hold linked clones of a
// template, as in pve-storage (volume_has_feature "clone" on a base volume).
var linkedCloneTypes = map[string]bool{
	"dir": true, "nfs": true, "cifs": true, "glusterfs": true, "btrfs": true,
	"lvmthin": true, "zfspool": true, "zfs": true, "rbd": true,
}

var diskKeyRe = regexp.MustCompile(`^(ide|sata|scsi|virtio|efidisk|tpmstate)\d+$`)

func isDiskKey(k string) bool { return diskKeyRe.MatchString(k) }

// netKeyRe matches the keys of network devices.
var netKeyRe = regexp.MustCompile(`^net\d+$`)

// unicastMACRe is the MAC address check of pve-common: the I/G bit must not
// be set.
var unicastMACRe = regexp.MustCompile(`(?i)^[0-9a-f][02468ace](:[0-9a-f]{2}){5}$`)

// netMAC returns the MAC address of a network device option such as
// "virtio=BC:24:11:00:00:01,bridge=vmbr0", or "".
func netMAC(v string) string {
	first, _, _ := strings.Cut(v, ",")
	if _, mac, ok := strings.Cut(first, "="); ok && strings.Count(mac, ":") == 5 {
		return mac
	}
	for _, part := range strings.Split(v, ",") {
		if mac, ok := strings.CutPrefix(part, "macaddr="); ok {
			return mac
		}
	}
	return ""
}

// setNetMAC replaces the MAC address of a network device option.
func setNetMAC(v, mac string) string {
	first, rest, hasRest := strings.Cut(v, ",")
	model, _, _ := strings.Cut(first, "=")
	v = model + "=" + mac
	if hasRest {
		v += "," + rest
	}
	return v
}

// cloneDisk rewrites a disk option for the clone, for example
// "VM-Thin:base-9000-disk-0,size=3G" to
// "VM-Thin:base-9000-disk-0/vm-7001-disk-0,size=3G" (linked) or
// "VM-Thin:vm-7001-disk-0,size=3G" (full).
func cloneDisk(v string, src, dst int, storage string, full bool) string {
	vol, opts, _ := strings.Cut(v, ",")
	store, name, ok := strings.Cut(vol, ":")
	if !ok {
		return v
	}
	if name == "cloudinit" || strings.HasSuffix(name, "-cloudinit") {
		name = fmt.Sprintf("vm-%d-cloudinit", dst)
	} else {
		idx := name[strings.LastIndex(name, "-")+1:]
		newName := fmt.Sprintf("vm-%d-disk-%s", dst, idx)
		if full {
			name = newName
		} else {
			name = name + "/" + newName
		}
	}
	if full && storage != "" {
		store = storage
	}
	out := store + ":" + name
	if opts != "" {
		out += "," + opts
	}
	return out
}

// setOption sets key=value in a Proxmox property string.
func setOption(v, key, value string) string {
	parts := strings.Split(v, ",")
	for i, p := range parts {
		if strings.HasPrefix(p, key+"=") {
			parts[i] = key + "=" + value
			return strings.Join(parts, ",")
		}
	}
	return v + "," + key + "=" + value
}

var integerRe = regexp.MustCompile(`^[0-9]+$`)

// configValue returns a config value with the JSON type Proxmox uses:
// integer options are numbers, everything else is a string.
func configValue(key, v string) any {
	switch key {
	case "name", "description", "tags", "memory":
		return v
	}
	if integerRe.MatchString(v) {
		n, err := strconv.Atoi(v)
		if err == nil {
			return n
		}
	}
	return v
}

func sortedVMIDs(m map[int]*VM) []int {
	ids := slices.Collect(maps.Keys(m))
	sort.Ints(ids)
	return ids
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func isTrue(s string) bool {
	return s == "1" || strings.EqualFold(s, "true")
}

func majorMinor(v string) string {
	parts := strings.SplitN(v, ".", 3)
	if len(parts) < 2 {
		return v
	}
	return parts[0] + "." + parts[1]
}
