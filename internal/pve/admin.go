// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package pve

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	proxmox "github.com/luthermonson/go-proxmox"
)

// This file holds the administrative calls used by the init command:
// access control, pools, storage and VM creation.

// Timeouts of the init tasks.
var (
	DownloadTimeout = 30 * time.Minute
	CreateTimeout   = 30 * time.Minute
)

// Role is a Proxmox role.
type Role struct {
	ID      string
	Privs   []string
	Special bool // built-in role
}

// Roles lists the roles.
func (c *Client) Roles(ctx context.Context) ([]Role, error) {
	var raw []struct {
		RoleID  string   `json:"roleid"`
		Privs   string   `json:"privs"`
		Special flexBool `json:"special"`
	}
	if err := c.api.Get(ctx, "/access/roles", &raw); err != nil {
		return nil, fmt.Errorf("listing roles: %w", err)
	}
	out := make([]Role, 0, len(raw))
	for _, r := range raw {
		out = append(out, Role{ID: r.RoleID, Privs: splitList(r.Privs), Special: bool(r.Special)})
	}
	return out, nil
}

// CreateRole creates a role with privs.
func (c *Client) CreateRole(ctx context.Context, id string, privs []string) error {
	err := c.api.Post(ctx, "/access/roles", map[string]any{"roleid": id, "privs": strings.Join(privs, ",")}, nil)
	if err != nil {
		return fmt.Errorf("creating role %s: %w", id, err)
	}
	return nil
}

// SetRolePrivs replaces the privileges of a role.
func (c *Client) SetRolePrivs(ctx context.Context, id string, privs []string) error {
	err := c.api.Put(ctx, "/access/roles/"+url.PathEscape(id), map[string]any{"privs": strings.Join(privs, ","), "append": 0}, nil)
	if err != nil {
		return fmt.Errorf("updating role %s: %w", id, err)
	}
	return nil
}

// UserExists reports whether a user exists.
func (c *Client) UserExists(ctx context.Context, userid string) (bool, error) {
	var raw []struct {
		UserID string `json:"userid"`
	}
	if err := c.api.Get(ctx, "/access/users", &raw); err != nil {
		return false, fmt.Errorf("listing users: %w", err)
	}
	for _, u := range raw {
		if u.UserID == userid {
			return true, nil
		}
	}
	return false, nil
}

// CreateUser creates a user without password: it can only log in with API
// tokens.
func (c *Client) CreateUser(ctx context.Context, userid, comment string) error {
	err := c.api.Post(ctx, "/access/users", map[string]any{"userid": userid, "comment": comment}, nil)
	if err != nil {
		return fmt.Errorf("creating user %s: %w", userid, err)
	}
	return nil
}

// Tokens lists the API token names of a user.
func (c *Client) Tokens(ctx context.Context, userid string) ([]string, error) {
	var raw []struct {
		TokenID string `json:"tokenid"`
	}
	if err := c.api.Get(ctx, "/access/users/"+url.PathEscape(userid)+"/token", &raw); err != nil {
		return nil, fmt.Errorf("listing the API tokens of %s: %w", userid, err)
	}
	out := make([]string, 0, len(raw))
	for _, t := range raw {
		out = append(out, t.TokenID)
	}
	return out, nil
}

// CreateToken creates an API token that shares the privileges of its user
// (no privilege separation) and returns its full ID and its secret. expire
// is a Unix time, 0 for never.
func (c *Client) CreateToken(ctx context.Context, userid, name, comment string, expire int64) (fullID, secret string, err error) {
	var res struct {
		FullTokenID string `json:"full-tokenid"`
		Value       string `json:"value"`
	}
	body := map[string]any{"privsep": 0, "comment": comment, "expire": expire}
	if err := c.api.Post(ctx, "/access/users/"+url.PathEscape(userid)+"/token/"+url.PathEscape(name), body, &res); err != nil {
		return "", "", fmt.Errorf("creating API token %s!%s: %w", userid, name, err)
	}
	if res.Value == "" {
		return "", "", fmt.Errorf("creating API token %s!%s: the answer has no secret", userid, name)
	}
	if res.FullTokenID == "" {
		res.FullTokenID = userid + "!" + name
	}
	return res.FullTokenID, res.Value, nil
}

// DeleteToken deletes an API token.
func (c *Client) DeleteToken(ctx context.Context, userid, name string) error {
	if err := c.api.Delete(ctx, "/access/users/"+url.PathEscape(userid)+"/token/"+url.PathEscape(name), nil); err != nil {
		return fmt.Errorf("deleting API token %s!%s: %w", userid, name, err)
	}
	return nil
}

// ACL is an access control list entry.
type ACL struct {
	Path      string
	Type      string // "user", "group" or "token"
	UGID      string // user, group or token ID
	RoleID    string
	Propagate bool
}

// ACLs lists the access control list.
func (c *Client) ACLs(ctx context.Context) ([]ACL, error) {
	var raw []struct {
		Path      string   `json:"path"`
		Type      string   `json:"type"`
		UGID      string   `json:"ugid"`
		RoleID    string   `json:"roleid"`
		Propagate flexBool `json:"propagate"`
	}
	if err := c.api.Get(ctx, "/access/acl", &raw); err != nil {
		return nil, fmt.Errorf("listing ACLs: %w", err)
	}
	out := make([]ACL, 0, len(raw))
	for _, a := range raw {
		out = append(out, ACL{Path: a.Path, Type: a.Type, UGID: a.UGID, RoleID: a.RoleID, Propagate: bool(a.Propagate)})
	}
	return out, nil
}

// GrantUser gives role to a user on path.
func (c *Client) GrantUser(ctx context.Context, path, role, userid string, propagate bool) error {
	body := map[string]any{"path": path, "roles": role, "users": userid, "propagate": boolInt(propagate)}
	if err := c.api.Put(ctx, "/access/acl", body, nil); err != nil {
		return fmt.Errorf("granting %s on %s to %s: %w", role, path, userid, err)
	}
	return nil
}

// Pools lists the resource pool IDs.
func (c *Client) Pools(ctx context.Context) ([]string, error) {
	var raw []struct {
		PoolID string `json:"poolid"`
	}
	if err := c.api.Get(ctx, "/pools", &raw); err != nil {
		return nil, fmt.Errorf("listing pools: %w", err)
	}
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		out = append(out, p.PoolID)
	}
	return out, nil
}

// CreatePool creates a resource pool.
func (c *Client) CreatePool(ctx context.Context, id, comment string) error {
	if err := c.api.Post(ctx, "/pools", map[string]any{"poolid": id, "comment": comment}, nil); err != nil {
		return fmt.Errorf("creating pool %s: %w", id, err)
	}
	return nil
}

// StorageConfig is the cluster-wide definition of a storage.
type StorageConfig struct {
	ID       string
	Type     string
	Path     string
	Content  []string
	Nodes    []string // empty means all nodes
	Shared   bool
	Disabled bool
}

// AvailableOn reports whether the storage is configured for node.
func (s StorageConfig) AvailableOn(node string) bool {
	return !s.Disabled && (len(s.Nodes) == 0 || slices.Contains(s.Nodes, node))
}

// StorageConfigs lists the storage definitions.
func (c *Client) StorageConfigs(ctx context.Context) ([]StorageConfig, error) {
	var raw []struct {
		Storage string   `json:"storage"`
		Type    string   `json:"type"`
		Path    string   `json:"path"`
		Content string   `json:"content"`
		Nodes   string   `json:"nodes"`
		Shared  flexBool `json:"shared"`
		Disable flexBool `json:"disable"`
	}
	if err := c.api.Get(ctx, "/storage", &raw); err != nil {
		return nil, fmt.Errorf("listing storages: %w", err)
	}
	out := make([]StorageConfig, 0, len(raw))
	for _, s := range raw {
		out = append(out, StorageConfig{
			ID: s.Storage, Type: s.Type, Path: s.Path,
			Content: splitList(s.Content), Nodes: splitList(s.Nodes),
			Shared: bool(s.Shared), Disabled: bool(s.Disable),
		})
	}
	return out, nil
}

// CreateDirStorage creates a directory storage. Proxmox creates the
// directory on each node when it first activates the storage.
func (c *Client) CreateDirStorage(ctx context.Context, id, path string, content, nodes []string) error {
	body := map[string]any{"storage": id, "type": "dir", "path": path, "content": strings.Join(content, ",")}
	if len(nodes) > 0 {
		body["nodes"] = strings.Join(nodes, ",")
	}
	if err := c.api.Post(ctx, "/storage", body, nil); err != nil {
		return fmt.Errorf("creating storage %s: %w", id, err)
	}
	return nil
}

// UpdateStorage changes the content types and nodes of a storage. Nil
// slices are left unchanged; an empty nodes slice means all nodes.
func (c *Client) UpdateStorage(ctx context.Context, id string, content, nodes []string) error {
	body := map[string]any{}
	if content != nil {
		body["content"] = strings.Join(content, ",")
	}
	if nodes != nil {
		if len(nodes) == 0 {
			body["delete"] = "nodes"
		} else {
			body["nodes"] = strings.Join(nodes, ",")
		}
	}
	if len(body) == 0 {
		return nil
	}
	if err := c.api.Put(ctx, "/storage/"+url.PathEscape(id), body, nil); err != nil {
		return fmt.Errorf("updating storage %s: %w", id, err)
	}
	return nil
}

// NodeStorage is the state of a storage on one node.
type NodeStorage struct {
	ID      string
	Type    string
	Content []string
	Shared  bool
	Active  bool
	Enabled bool
	Avail   uint64
	Total   uint64
}

// NodeStorages lists the storages enabled on node.
func (c *Client) NodeStorages(ctx context.Context, node string) ([]NodeStorage, error) {
	var raw []struct {
		Storage string   `json:"storage"`
		Type    string   `json:"type"`
		Content string   `json:"content"`
		Shared  flexBool `json:"shared"`
		Active  flexBool `json:"active"`
		Enabled flexBool `json:"enabled"`
		Avail   uint64   `json:"avail"`
		Total   uint64   `json:"total"`
	}
	if err := c.api.Get(ctx, "/nodes/"+url.PathEscape(node)+"/storage", &raw); err != nil {
		return nil, fmt.Errorf("listing the storages of %s: %w", node, err)
	}
	out := make([]NodeStorage, 0, len(raw))
	for _, s := range raw {
		out = append(out, NodeStorage{
			ID: s.Storage, Type: s.Type, Content: splitList(s.Content),
			Shared: bool(s.Shared), Active: bool(s.Active), Enabled: bool(s.Enabled),
			Avail: s.Avail, Total: s.Total,
		})
	}
	return out, nil
}

// Volumes lists the volume IDs of a content type on a storage of node.
func (c *Client) Volumes(ctx context.Context, node, storage, content string) ([]string, error) {
	var raw []struct {
		VolID string `json:"volid"`
	}
	p := fmt.Sprintf("/nodes/%s/storage/%s/content?content=%s", url.PathEscape(node), url.PathEscape(storage), url.QueryEscape(content))
	if err := c.api.Get(ctx, p, &raw); err != nil {
		return nil, fmt.Errorf("listing %s volumes of %s on %s: %w", content, storage, node, err)
	}
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		out = append(out, v.VolID)
	}
	return out, nil
}

// Download describes a file that a node downloads into a storage.
type Download struct {
	URL               string
	Content           string // "iso", "vztmpl" or "import"
	Filename          string
	Checksum          string
	ChecksumAlgorithm string // for example "sha512"
}

// DownloadURL makes node download a file into storage and waits.
func (c *Client) DownloadURL(ctx context.Context, node, storage string, d Download) error {
	body := map[string]any{"url": d.URL, "content": d.Content, "filename": d.Filename}
	if d.Checksum != "" {
		body["checksum"] = d.Checksum
		body["checksum-algorithm"] = d.ChecksumAlgorithm
	}
	var upid string
	p := fmt.Sprintf("/nodes/%s/storage/%s/download-url", url.PathEscape(node), url.PathEscape(storage))
	if err := c.api.Post(ctx, p, body, &upid); err != nil {
		return fmt.Errorf("downloading %s to %s on %s: %w", d.URL, storage, node, err)
	}
	if err := c.wait(ctx, proxmox.NewTask(proxmox.UPID(upid), c.api), DownloadTimeout); err != nil {
		return fmt.Errorf("downloading %s to %s on %s: %w", d.URL, storage, node, err)
	}
	return nil
}

// Bridge is a Linux or Open vSwitch bridge, or an SDN VNet, of a node.
type Bridge struct {
	Name      string
	Active    bool
	VLANAware bool
	// Zone is the SDN zone that permissions use: "localnetwork" for a
	// bridge, the zone of the VNet for a VNet.
	Zone string
}

// LocalNetworkZone is the SDN zone of the bridges that are not VNets.
const LocalNetworkZone = "localnetwork"

// Bridges lists the bridges and the SDN VNets of node.
func (c *Client) Bridges(ctx context.Context, node string) ([]Bridge, error) {
	var raw []struct {
		Iface     string   `json:"iface"`
		Type      string   `json:"type"`
		Active    flexBool `json:"active"`
		VLANAware flexBool `json:"bridge_vlan_aware"`
	}
	if err := c.api.Get(ctx, "/nodes/"+url.PathEscape(node)+"/network?type=any_bridge", &raw); err != nil {
		return nil, fmt.Errorf("listing the bridges of %s: %w", node, err)
	}
	out := make([]Bridge, 0, len(raw))
	for _, b := range raw {
		br := Bridge{Name: b.Iface, Active: bool(b.Active), VLANAware: bool(b.VLANAware), Zone: LocalNetworkZone}
		if b.Type == "vnet" {
			var vnet struct {
				Zone string `json:"zone"`
			}
			if err := c.api.Get(ctx, "/cluster/sdn/vnets/"+url.PathEscape(b.Iface), &vnet); err != nil {
				return nil, fmt.Errorf("reading the zone of SDN VNet %s: %w", b.Iface, err)
			}
			br.Zone = vnet.Zone
		}
		out = append(out, br)
	}
	slices.SortFunc(out, func(a, b Bridge) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// ClusterNode is a node as /cluster/status reports it.
type ClusterNode struct {
	Name   string
	IP     string
	Local  bool // the node that answered the request
	Online bool
}

// ClusterNodes lists the nodes with their cluster IP address.
func (c *Client) ClusterNodes(ctx context.Context) ([]ClusterNode, error) {
	var raw []struct {
		Type   string   `json:"type"`
		Name   string   `json:"name"`
		IP     string   `json:"ip"`
		Local  flexBool `json:"local"`
		Online flexBool `json:"online"`
	}
	if err := c.api.Get(ctx, "/cluster/status", &raw); err != nil {
		return nil, fmt.Errorf("reading the cluster status: %w", err)
	}
	var out []ClusterNode
	for _, n := range raw {
		if n.Type == "node" {
			out = append(out, ClusterNode{Name: n.Name, IP: n.IP, Local: bool(n.Local), Online: bool(n.Online)})
		}
	}
	return out, nil
}

// CreateVM creates a VM with the given options and waits. Disks may use
// "<storage>:0,import-from=<volume>" to import an image.
func (c *Client) CreateVM(ctx context.Context, node string, vmid int, opts map[string]string) error {
	body := map[string]any{"vmid": vmid}
	for k, v := range opts {
		body[k] = v
	}
	var upid string
	if err := c.api.Post(ctx, "/nodes/"+url.PathEscape(node)+"/qemu", body, &upid); err != nil {
		return fmt.Errorf("creating VM %d: %w", vmid, err)
	}
	if err := c.wait(ctx, proxmox.NewTask(proxmox.UPID(upid), c.api), CreateTimeout); err != nil {
		return fmt.Errorf("creating VM %d: %w", vmid, err)
	}
	return nil
}

// ConvertToTemplate turns a stopped VM into a template and waits.
func (c *Client) ConvertToTemplate(ctx context.Context, node string, vmid int) error {
	var upid string
	if err := c.api.Post(ctx, fmt.Sprintf("/nodes/%s/qemu/%d/template", url.PathEscape(node), vmid), nil, &upid); err != nil {
		return fmt.Errorf("converting VM %d to a template: %w", vmid, err)
	}
	if err := c.wait(ctx, proxmox.NewTask(proxmox.UPID(upid), c.api), CreateTimeout); err != nil {
		return fmt.Errorf("converting VM %d to a template: %w", vmid, err)
	}
	return nil
}

// AgentReadFile reads a small file inside a running VM through the QEMU
// guest agent.
func (c *Client) AgentReadFile(ctx context.Context, node string, vmid int, file string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, AgentTimeout)
	defer cancel()
	var res struct {
		Content string `json:"content"`
	}
	p := fmt.Sprintf("/nodes/%s/qemu/%d/agent/file-read?file=%s", url.PathEscape(node), vmid, url.QueryEscape(file))
	if err := c.api.Get(ctx, p, &res); err != nil {
		return "", fmt.Errorf("reading %s in VM %d: %w", file, vmid, err)
	}
	return res.Content, nil
}

// flexBool decodes the many ways Proxmox writes booleans: 0/1, "0"/"1",
// true/false.
type flexBool bool

func (b *flexBool) UnmarshalJSON(data []byte) error {
	s := strings.Trim(string(data), `"`)
	switch s {
	case "", "null", "0", "false":
		*b = false
		return nil
	case "1", "true":
		*b = true
		return nil
	}
	if i, err := strconv.Atoi(s); err == nil {
		*b = i != 0
		return nil
	}
	return fmt.Errorf("invalid boolean %s", data)
}

// splitList splits a Proxmox comma (or space) separated list.
func splitList(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == ' ' || r == ';' })
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
