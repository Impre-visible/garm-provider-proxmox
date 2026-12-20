// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package pvefake

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// This file fakes the administrative API used by the init command: logins,
// access control, pools, storage definitions, VM creation and templates.

// ACL is a fake access control list entry.
type ACL struct {
	Path      string
	Type      string // "user" or "token"
	UGID      string
	Role      string
	Propagate bool
}

// Storage is a fake storage definition.
type Storage struct {
	ID      string
	Type    string
	Path    string
	Content []string
	Nodes   []string // empty means all nodes
	Shared  bool
}

type accessState struct {
	tokens    map[string]string   // full token ID -> secret (besides the primary token)
	passwords map[string]string   // user -> password
	tfa       map[string]bool     // users with a second factor
	tickets   map[string]string   // ticket -> user
	users     map[string]bool     // user IDs
	userToks  map[string][]string // user -> token names
	roles     map[string][]string // role -> privileges
	special   map[string]bool     // built-in roles
	acls      []ACL
	pools     map[string]bool
	storages  map[string]*Storage
	vnets     map[string]string // SDN VNet -> zone
}

func newAccessState() accessState {
	return accessState{
		tokens:    map[string]string{},
		passwords: map[string]string{},
		tfa:       map[string]bool{},
		tickets:   map[string]string{},
		users:     map[string]bool{"root@pam": true},
		userToks:  map[string][]string{},
		roles: map[string][]string{
			"Administrator":   {"Sys.Modify", "VM.Allocate"},
			"PVETemplateUser": {"VM.Audit", "VM.Clone"},
			"PVESDNUser":      {"SDN.Audit", "SDN.Use"},
		},
		special:  map[string]bool{"Administrator": true, "PVETemplateUser": true, "PVESDNUser": true},
		pools:    map[string]bool{},
		storages: map[string]*Storage{},
		vnets:    map[string]string{},
	}
}

// AddToken adds an API token that the server accepts.
func (s *Server) AddToken(fullID, secret string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.access.tokens[fullID] = secret
	user, name, _ := strings.Cut(fullID, "!")
	s.access.users[user] = true
	if !slices.Contains(s.access.userToks[user], name) {
		s.access.userToks[user] = append(s.access.userToks[user], name)
	}
}

// RemoveToken removes an API token.
func (s *Server) RemoveToken(fullID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeToken(fullID)
}

func (s *Server) removeToken(fullID string) {
	delete(s.access.tokens, fullID)
	user, name, _ := strings.Cut(fullID, "!")
	s.access.userToks[user] = slices.DeleteFunc(s.access.userToks[user], func(n string) bool { return n == name })
}

// HasToken reports whether an API token exists.
func (s *Server) HasToken(fullID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.access.tokens[fullID]
	return ok
}

// TokenSecretOf returns the secret of an API token.
func (s *Server) TokenSecretOf(fullID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.access.tokens[fullID]
}

// AddPassword lets user log in with password. With tfa, the login needs a
// second factor.
func (s *Server) AddPassword(user, password string, tfa bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.access.users[user] = true
	s.access.passwords[user] = password
	s.access.tfa[user] = tfa
}

// AddStorage adds or replaces a storage definition.
func (s *Server) AddStorage(st Storage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.access.storages[st.ID] = &st
}

// AddVNet adds an SDN VNet in zone. Every node lists it as a bridge.
func (s *Server) AddVNet(vnet, zone string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.access.vnets[vnet] = zone
}

// GetStorage returns a copy of a storage definition.
func (s *Server) GetStorage(id string) (Storage, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.access.storages[id]
	if !ok {
		return Storage{}, false
	}
	return *st, true
}

// Role returns the privileges of a role.
func (s *Server) Role(id string) ([]string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.access.roles[id]
	return slices.Clone(p), ok
}

// SetRole adds or replaces a role.
func (s *Server) SetRole(id string, privs []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.access.roles[id] = slices.Clone(privs)
}

// ACLs returns the ACL entries.
func (s *Server) ACLs() []ACL {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.access.acls)
}

// HasUser reports whether a user exists.
func (s *Server) HasUser(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.access.users[id]
}

// HasPool reports whether a pool exists.
func (s *Server) HasPool(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.access.pools[id]
}

func (s *Server) authenticated(r *http.Request) bool {
	auth := r.Header.Get("Authorization")
	if auth == fmt.Sprintf("PVEAPIToken=%s=%s", s.TokenID, s.TokenSecret) {
		return true
	}
	if id, secret, ok := strings.Cut(strings.TrimPrefix(auth, "PVEAPIToken="), "="); ok && strings.HasPrefix(auth, "PVEAPIToken=") {
		if want, ok := s.access.tokens[id]; ok && want == secret {
			return true
		}
	}
	if c, err := r.Cookie("PVEAuthCookie"); err == nil {
		if _, ok := s.access.tickets[c.Value]; ok {
			// Like Proxmox, writes also need the CSRF token.
			return r.Method == http.MethodGet || r.Header.Get("CSRFPreventionToken") != ""
		}
	}
	return false
}

func (s *Server) ticket(w http.ResponseWriter, r *http.Request) {
	params, err := readParams(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	user := params["username"]
	if params["realm"] != "" && !strings.Contains(user, "@") {
		user += "@" + params["realm"]
	}
	want, ok := s.access.passwords[user]
	if !ok || want != params["password"] {
		writeErr(w, http.StatusUnauthorized, "authentication failure")
		return
	}
	ticket := "PVE:" + user + ":" + randomHex(8)
	if s.access.tfa[user] {
		ticket = "PVE:!tfa!" + randomHex(8)
	} else {
		s.access.tickets[ticket] = user
	}
	writeData(w, map[string]any{"ticket": ticket, "CSRFPreventionToken": randomHex(8), "username": user})
}

var (
	reRole      = regexp.MustCompile(`^/access/roles/([^/]+)$`)
	reUserToks  = regexp.MustCompile(`^/access/users/([^/]+)/token$`)
	reUserTok   = regexp.MustCompile(`^/access/users/([^/]+)/token/([^/]+)$`)
	reStorageID = regexp.MustCompile(`^/storage/([^/]+)$`)
	reNodeStor  = regexp.MustCompile(`^/nodes/([^/]+)/storage$`)
	reNodeNet   = regexp.MustCompile(`^/nodes/([^/]+)/network$`)
	reVNet      = regexp.MustCompile(`^/cluster/sdn/vnets/([^/]+)$`)
	reNodeQemu  = regexp.MustCompile(`^/nodes/([^/]+)/qemu$`)
)

// serveAdmin handles the administrative endpoints. It returns false for
// other paths.
func (s *Server) serveAdmin(w http.ResponseWriter, r *http.Request, path string) bool {
	get, post, put, del := r.Method == http.MethodGet, r.Method == http.MethodPost, r.Method == http.MethodPut, r.Method == http.MethodDelete
	switch {
	case get && path == "/access/roles":
		out := []map[string]any{}
		for _, id := range slices.Sorted(maps.Keys(s.access.roles)) {
			out = append(out, map[string]any{"roleid": id, "privs": strings.Join(s.access.roles[id], ","), "special": boolInt(s.access.special[id])})
		}
		writeData(w, out)
	case post && path == "/access/roles":
		p, ok := s.params(w, r)
		if !ok {
			return true
		}
		if _, exists := s.access.roles[p["roleid"]]; exists {
			writeErr(w, http.StatusInternalServerError, fmt.Sprintf("create role failed: role '%s' already exists", p["roleid"]))
			return true
		}
		s.access.roles[p["roleid"]] = splitList(p["privs"])
		writeData(w, nil)
	case put && reRole.MatchString(path):
		id := reRole.FindStringSubmatch(path)[1]
		p, ok := s.params(w, r)
		if !ok {
			return true
		}
		if _, exists := s.access.roles[id]; !exists || s.access.special[id] {
			writeErr(w, http.StatusInternalServerError, fmt.Sprintf("role '%s' does not exist or is built in", id))
			return true
		}
		privs := splitList(p["privs"])
		if isTrue(p["append"]) {
			privs = append(s.access.roles[id], privs...)
		}
		s.access.roles[id] = privs
		writeData(w, nil)
	case get && path == "/access/users":
		out := []map[string]any{}
		for _, id := range slices.Sorted(maps.Keys(s.access.users)) {
			out = append(out, map[string]any{"userid": id, "enable": 1})
		}
		writeData(w, out)
	case post && path == "/access/users":
		p, ok := s.params(w, r)
		if !ok {
			return true
		}
		if s.access.users[p["userid"]] {
			writeErr(w, http.StatusInternalServerError, fmt.Sprintf("create user failed: user '%s' already exists", p["userid"]))
			return true
		}
		s.access.users[p["userid"]] = true
		writeData(w, nil)
	case get && reUserToks.MatchString(path):
		user := reUserToks.FindStringSubmatch(path)[1]
		if !s.access.users[user] {
			writeErr(w, http.StatusInternalServerError, fmt.Sprintf("no such user ('%s')", user))
			return true
		}
		out := []map[string]any{}
		for _, name := range s.access.userToks[user] {
			out = append(out, map[string]any{"tokenid": name, "privsep": 0})
		}
		writeData(w, out)
	case post && reUserTok.MatchString(path):
		m := reUserTok.FindStringSubmatch(path)
		user, name := m[1], m[2]
		if _, ok := s.params(w, r); !ok {
			return true
		}
		if !s.access.users[user] {
			writeErr(w, http.StatusInternalServerError, fmt.Sprintf("no such user ('%s')", user))
			return true
		}
		if slices.Contains(s.access.userToks[user], name) {
			writeErr(w, http.StatusInternalServerError, "Token already exists.")
			return true
		}
		full := user + "!" + name
		secret := randomHex(16)
		s.access.tokens[full] = secret
		s.access.userToks[user] = append(s.access.userToks[user], name)
		writeData(w, map[string]any{"full-tokenid": full, "value": secret, "info": map[string]any{"privsep": 0}})
	case del && reUserTok.MatchString(path):
		m := reUserTok.FindStringSubmatch(path)
		if !slices.Contains(s.access.userToks[m[1]], m[2]) {
			writeErr(w, http.StatusInternalServerError, fmt.Sprintf("no such token '%s' for user '%s'", m[2], m[1]))
			return true
		}
		s.removeToken(m[1] + "!" + m[2])
		writeData(w, nil)
	case get && path == "/access/acl":
		out := []map[string]any{}
		for _, a := range s.access.acls {
			out = append(out, map[string]any{"path": a.Path, "type": a.Type, "ugid": a.UGID, "roleid": a.Role, "propagate": boolInt(a.Propagate)})
		}
		writeData(w, out)
	case put && path == "/access/acl":
		s.updateACL(w, r)
	case get && path == "/pools":
		out := []map[string]any{}
		for _, id := range slices.Sorted(maps.Keys(s.access.pools)) {
			out = append(out, map[string]any{"poolid": id})
		}
		writeData(w, out)
	case post && path == "/pools":
		p, ok := s.params(w, r)
		if !ok {
			return true
		}
		if s.access.pools[p["poolid"]] {
			writeErr(w, http.StatusInternalServerError, fmt.Sprintf("pool '%s' already exists", p["poolid"]))
			return true
		}
		s.access.pools[p["poolid"]] = true
		writeData(w, nil)
	case get && path == "/storage":
		out := []map[string]any{}
		for _, id := range slices.Sorted(maps.Keys(s.access.storages)) {
			st := s.access.storages[id]
			e := map[string]any{"storage": st.ID, "type": st.Type, "content": strings.Join(st.Content, ","), "shared": boolInt(st.Shared)}
			if st.Path != "" {
				e["path"] = st.Path
			}
			if len(st.Nodes) > 0 {
				e["nodes"] = strings.Join(st.Nodes, ",")
			}
			out = append(out, e)
		}
		writeData(w, out)
	case post && path == "/storage":
		s.createStorage(w, r)
	case put && reStorageID.MatchString(path):
		s.updateStorage(w, r, reStorageID.FindStringSubmatch(path)[1])
	case get && reNodeStor.MatchString(path):
		node := reNodeStor.FindStringSubmatch(path)[1]
		out := []map[string]any{}
		for _, id := range slices.Sorted(maps.Keys(s.access.storages)) {
			st := s.access.storages[id]
			if len(st.Nodes) > 0 && !slices.Contains(st.Nodes, node) {
				continue
			}
			out = append(out, map[string]any{
				"storage": st.ID, "type": st.Type, "content": strings.Join(st.Content, ","),
				"shared": boolInt(st.Shared), "active": 1, "enabled": 1,
				"avail": 100 << 30, "total": 200 << 30,
			})
		}
		writeData(w, out)
	case get && reNodeNet.MatchString(path):
		node := reNodeNet.FindStringSubmatch(path)[1]
		n, ok := s.nodes[node]
		if !ok {
			writeErr(w, http.StatusInternalServerError, "no such node")
			return true
		}
		bridges := n.Bridges
		if bridges == nil {
			bridges = []string{"vmbr0"}
		}
		out := []map[string]any{}
		for _, b := range bridges {
			out = append(out, map[string]any{"iface": b, "type": "bridge", "active": 1})
		}
		// Like type=any_bridge: the VNets come with no zone.
		for _, v := range slices.Sorted(maps.Keys(s.access.vnets)) {
			out = append(out, map[string]any{"iface": v, "type": "vnet", "active": "1"})
		}
		writeData(w, out)
	case get && reVNet.MatchString(path):
		vnet := reVNet.FindStringSubmatch(path)[1]
		zone, ok := s.access.vnets[vnet]
		if !ok {
			writeErr(w, http.StatusInternalServerError, fmt.Sprintf("sdn vnet '%s' does not exist", vnet))
			return true
		}
		writeData(w, map[string]any{"vnet": vnet, "zone": zone, "type": "vnet"})
	case get && path == "/cluster/status":
		out := []map[string]any{{"type": "cluster", "name": "fake", "nodes": len(s.nodes)}}
		names := slices.Sorted(maps.Keys(s.nodes))
		for i, name := range names {
			n := s.nodes[name]
			out = append(out, map[string]any{"type": "node", "name": name, "ip": n.IP, "online": boolInt(n.Online), "local": boolInt(i == 0)})
		}
		writeData(w, out)
	case post && reNodeQemu.MatchString(path):
		s.createVM(w, r, reNodeQemu.FindStringSubmatch(path)[1])
	default:
		return false
	}
	return true
}

func (s *Server) params(w http.ResponseWriter, r *http.Request) (map[string]string, bool) {
	p, err := readParams(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return nil, false
	}
	return p, true
}

func (s *Server) updateACL(w http.ResponseWriter, r *http.Request) {
	p, ok := s.params(w, r)
	if !ok {
		return
	}
	propagate := p["propagate"] == "" || isTrue(p["propagate"])
	var who []ACL
	for _, u := range splitList(p["users"]) {
		if !s.access.users[u] {
			writeErr(w, http.StatusInternalServerError, fmt.Sprintf("user '%s' does not exist", u))
			return
		}
		who = append(who, ACL{Type: "user", UGID: u})
	}
	for _, t := range splitList(p["tokens"]) {
		who = append(who, ACL{Type: "token", UGID: t})
	}
	for _, role := range splitList(p["roles"]) {
		if _, ok := s.access.roles[role]; !ok {
			writeErr(w, http.StatusInternalServerError, fmt.Sprintf("role '%s' does not exist", role))
			return
		}
		for _, a := range who {
			a.Path, a.Role, a.Propagate = p["path"], role, propagate
			s.access.acls = slices.DeleteFunc(s.access.acls, func(o ACL) bool {
				return o.Path == a.Path && o.UGID == a.UGID && o.Role == a.Role
			})
			if !isTrue(p["delete"]) {
				s.access.acls = append(s.access.acls, a)
			}
		}
	}
	writeData(w, nil)
}

func (s *Server) createStorage(w http.ResponseWriter, r *http.Request) {
	p, ok := s.params(w, r)
	if !ok {
		return
	}
	id := p["storage"]
	if _, exists := s.access.storages[id]; exists {
		writeErr(w, http.StatusInternalServerError, fmt.Sprintf("create storage failed: storage ID '%s' already defined", id))
		return
	}
	if p["type"] != "dir" || !strings.HasPrefix(p["path"], "/") {
		writeErr(w, http.StatusBadRequest, "fake: only dir storages with an absolute path are implemented")
		return
	}
	s.access.storages[id] = &Storage{ID: id, Type: "dir", Path: p["path"], Content: splitList(p["content"]), Nodes: splitList(p["nodes"])}
	writeData(w, map[string]any{"storage": id, "type": "dir"})
}

func (s *Server) updateStorage(w http.ResponseWriter, r *http.Request, id string) {
	p, ok := s.params(w, r)
	if !ok {
		return
	}
	st, exists := s.access.storages[id]
	if !exists {
		writeErr(w, http.StatusInternalServerError, fmt.Sprintf("storage '%s' does not exist", id))
		return
	}
	if c, ok := p["content"]; ok {
		st.Content = splitList(c)
	}
	if n, ok := p["nodes"]; ok {
		st.Nodes = splitList(n)
	}
	if slices.Contains(splitList(p["delete"]), "nodes") {
		st.Nodes = nil
	}
	writeData(w, nil)
}

// downloadURL really downloads the URL (tests serve it locally) and checks
// the checksum, like a node does.
func (s *Server) downloadURL(w http.ResponseWriter, r *http.Request, node, storage string) {
	p, ok := s.params(w, r)
	if !ok {
		return
	}
	st, exists := s.access.storages[storage]
	if !exists {
		writeErr(w, http.StatusInternalServerError, fmt.Sprintf("storage '%s' does not exist", storage))
		return
	}
	if !slices.Contains(st.Content, p["content"]) {
		writeErr(w, http.StatusInternalServerError, fmt.Sprintf("storage '%s' is not configured for content-type '%s'", storage, p["content"]))
		return
	}
	if s.DownloadHook != nil {
		if data := s.DownloadHook(p["url"]); data != nil {
			s.volumes[fmt.Sprintf("%s:%s/%s", storage, p["content"], p["filename"])] = data
			s.newTask(w, node, "download", storage, "")
			return
		}
	}
	res, err := http.Get(p["url"]) //nolint:gosec,noctx // test fake
	if err != nil {
		s.newTask(w, node, "download", storage, "download failed: "+err.Error())
		return
	}
	data, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if err != nil || res.StatusCode != http.StatusOK {
		s.newTask(w, node, "download", storage, fmt.Sprintf("download failed: HTTP %d", res.StatusCode))
		return
	}
	if sum := p["checksum"]; sum != "" {
		var h hash.Hash
		switch p["checksum-algorithm"] {
		case "sha256":
			h = sha256.New()
		case "sha512":
			h = sha512.New()
		default:
			writeParamErr(w, "checksum-algorithm", "unsupported")
			return
		}
		h.Write(data)
		if got := hex.EncodeToString(h.Sum(nil)); !strings.EqualFold(got, sum) {
			s.newTask(w, node, "download", storage, fmt.Sprintf("checksum mismatch: got '%s' != expect '%s'", got, sum))
			return
		}
	}
	s.volumes[fmt.Sprintf("%s:%s/%s", storage, p["content"], p["filename"])] = data
	s.newTask(w, node, "download", storage, "")
}

var importFromRe = regexp.MustCompile(`^([^:,]+):0,(?:.*,)?import-from=([^,]+)(,.*)?$`)

func (s *Server) createVM(w http.ResponseWriter, r *http.Request, node string) {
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
	if _, exists := s.vms[vmid]; exists {
		writeErr(w, http.StatusInternalServerError, fmt.Sprintf("unable to create VM %d - VM %d already exists on node '%s'", vmid, vmid, s.vms[vmid].Node))
		return
	}
	cfg := map[string]string{}
	disk := 0
	for _, k := range slices.Sorted(maps.Keys(p)) {
		v := p[k]
		switch k {
		case "vmid", "pool", "start":
			continue
		}
		if m := importFromRe.FindStringSubmatch(v); isDiskKey(k) && m != nil {
			src := m[2]
			data, ok := s.volumes[src]
			if !ok {
				writeErr(w, http.StatusInternalServerError, fmt.Sprintf("volume '%s' does not exist", src))
				return
			}
			opts := strings.ReplaceAll(v[len(m[1])+2:], "import-from="+src, "")
			opts = strings.Trim(strings.ReplaceAll(opts, ",,", ","), ",")
			v = fmt.Sprintf("%s:vm-%d-disk-%d,%ssize=%dM", m[1], vmid, disk, optPrefix(opts), len(data)/(1<<20)+1)
			disk++
		}
		cfg[k] = v
	}
	if pool := p["pool"]; pool != "" && !s.access.pools[pool] {
		writeErr(w, http.StatusInternalServerError, fmt.Sprintf("pool '%s' does not exist", pool))
		return
	}
	s.vms[vmid] = &VM{VMID: vmid, Node: node, Status: "stopped", Pool: p["pool"], Config: cfg}
	s.newTask(w, node, "qmcreate", strconv.Itoa(vmid), "")
}

func optPrefix(opts string) string {
	if opts == "" {
		return ""
	}
	return opts + ","
}

func (s *Server) template(w http.ResponseWriter, vm *VM) {
	if vm.Status != "stopped" {
		writeErr(w, http.StatusInternalServerError, "you can't convert a template to a template while it is running")
		return
	}
	for k, v := range vm.Config {
		if isDiskKey(k) && !strings.Contains(v, "media=cdrom") {
			vm.Config[k] = strings.Replace(v, fmt.Sprintf(":vm-%d-", vm.VMID), fmt.Sprintf(":base-%d-", vm.VMID), 1)
		}
	}
	vm.Template = true
	vm.Config["template"] = "1"
	s.newTask(w, vm.Node, "qmtemplate", strconv.Itoa(vm.VMID), "")
}

func splitList(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ';' || r == ' ' })
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
