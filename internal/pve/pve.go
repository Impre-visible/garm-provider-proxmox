// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

// Package pve is a small layer over the go-proxmox library. It exposes the
// handful of Proxmox VE operations the provider needs, waits for the
// asynchronous tasks they start and classifies API errors.
package pve

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	proxmox "github.com/luthermonson/go-proxmox"

	"github.com/Impre-visible/garm-provider-proxmox/internal/config"
	"github.com/Impre-visible/garm-provider-proxmox/internal/logging"
)

// Default task timeouts. The caller context can make them shorter.
var (
	CloneTimeout  = 30 * time.Minute
	StartTimeout  = 5 * time.Minute
	StopTimeout   = 3 * time.Minute
	DeleteTimeout = 10 * time.Minute
	UploadTimeout = 5 * time.Minute
	ResizeTimeout = 10 * time.Minute
	AgentTimeout  = 5 * time.Second
)

// TaskPollInterval is how often running tasks are polled.
var TaskPollInterval = time.Second

// Options configures a Client. Set either TokenID and TokenSecret, or
// Username and Password (the client then logs in with a ticket).
type Options struct {
	URL                string
	TokenID            string
	TokenSecret        string
	Username           string
	Password           string
	InsecureSkipVerify bool
	CACertFile         string
	// TLSFingerprint pins the SHA-256 fingerprint of the server
	// certificate instead of verifying its chain.
	TLSFingerprint string
	Timeout        time.Duration
	UserAgent      string
	Logger         *slog.Logger
	// HTTPClient replaces the default HTTP client. Tests use it.
	HTTPClient *http.Client
}

// Client talks to the Proxmox VE API.
type Client struct {
	api *proxmox.Client
	log *slog.Logger
}

// New returns a Client. It does not contact the API.
func New(o Options) (*Client, error) {
	if o.Logger == nil {
		o.Logger = logging.Discard()
	}
	opts := []proxmox.Option{
		proxmox.WithLogger(logging.ProxmoxAdapter{Logger: o.Logger}),
	}
	if o.Username != "" {
		opts = append(opts, proxmox.WithCredentials(&proxmox.Credentials{Username: o.Username, Password: o.Password}))
	} else {
		opts = append(opts, proxmox.WithAPIToken(o.TokenID, o.TokenSecret))
	}
	if o.UserAgent != "" {
		opts = append(opts, proxmox.WithUserAgent(o.UserAgent))
	}
	if o.TLSFingerprint != "" {
		if o.InsecureSkipVerify || o.CACertFile != "" {
			return nil, errors.New("a TLS fingerprint excludes the other TLS options")
		}
		fp, err := config.ParseFingerprint(o.TLSFingerprint)
		if err != nil {
			return nil, fmt.Errorf("TLS fingerprint: %w", err)
		}
		if o.HTTPClient == nil {
			tr := http.DefaultTransport.(*http.Transport).Clone()
			tr.TLSClientConfig = PinnedTLSConfig(fp)
			o.HTTPClient = &http.Client{Transport: tr}
		}
	}
	if o.HTTPClient != nil {
		opts = append(opts, proxmox.WithHTTPClient(o.HTTPClient))
	}
	if o.InsecureSkipVerify {
		opts = append(opts, proxmox.WithInsecureSkipVerify())
	}
	if o.CACertFile != "" {
		pem, err := os.ReadFile(o.CACertFile)
		if err != nil {
			return nil, fmt.Errorf("reading CA file: %w", err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("CA file %s contains no PEM certificate", o.CACertFile)
		}
		opts = append(opts, proxmox.WithRootCAs(pool))
	}
	if o.Timeout > 0 {
		opts = append(opts, proxmox.WithTimeout(o.Timeout))
	}
	return &Client{
		api: proxmox.NewClient(o.URL, opts...),
		log: o.Logger,
	}, nil
}

// PinnedTLSConfig returns a TLS configuration that accepts exactly the
// server certificate whose SHA-256 fingerprint is fp, whoever signed it.
func PinnedTLSConfig(fp []byte) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		// The chain is not verified: VerifyConnection checks the pin.
		InsecureSkipVerify: true, //nolint:gosec // replaced by the fingerprint check
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("the server sent no certificate")
			}
			sum := sha256.Sum256(cs.PeerCertificates[0].Raw)
			if !bytes.Equal(sum[:], fp) {
				return fmt.Errorf("the server certificate fingerprint is %s, not the pinned %s",
					config.FormatFingerprint(sum[:]), config.FormatFingerprint(fp))
			}
			return nil
		},
	}
}

// ServerCertificate connects to the host of rawURL and returns the
// certificate it presents, without verifying it.
func ServerCertificate(ctx context.Context, rawURL string) (*x509.Certificate, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	host := u.Host
	if u.Port() == "" {
		host = net.JoinHostPort(u.Hostname(), "443")
	}
	d := tls.Dialer{Config: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}} //nolint:gosec // only reads the certificate
	conn, err := d.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, fmt.Errorf("connecting to %s: %w", host, err)
	}
	defer conn.Close()
	certs := conn.(*tls.Conn).ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return nil, fmt.Errorf("%s sent no certificate", host)
	}
	return certs[0], nil
}

// Fingerprint returns the SHA-256 fingerprint of a certificate.
func Fingerprint(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.Raw)
	return config.FormatFingerprint(sum[:])
}

// Login creates a session when the client uses a user name and password.
// It fails clearly when the account needs a second factor, which this
// program does not support.
func (c *Client) Login(ctx context.Context) error {
	if err := c.api.CreateSession(ctx); err != nil && !errors.Is(err, proxmox.ErrSessionExists) {
		return fmt.Errorf("logging in: %w", err)
	}
	if s := c.api.Session(); s != nil && strings.Contains(s.Ticket, "!tfa!") {
		return errors.New("logging in: this account uses two-factor authentication; use an API token instead")
	}
	return nil
}

// Guest is a VM or container as listed by /cluster/resources.
type Guest struct {
	VMID     int
	Type     string // "qemu" or "lxc"
	Name     string
	Node     string
	Status   string
	Pool     string
	Template bool
	Tags     []string
}

// HasTag reports whether the guest carries tag (case-insensitive, like
// Proxmox).
func (g Guest) HasTag(tag string) bool {
	for _, t := range g.Tags {
		if strings.EqualFold(t, tag) {
			return true
		}
	}
	return false
}

// Node is a cluster node.
type Node struct {
	Name   string
	Online bool
	Mem    uint64
	MaxMem uint64
}

// VM is the current state and configuration of a VM.
type VM struct {
	Node      string
	VMID      int
	Status    string
	QMPStatus string
	Lock      string
	Config    *proxmox.VirtualMachineConfig
}

// CloneSpec describes a clone operation.
type CloneSpec struct {
	NewID       int
	Name        string
	Description string
	Pool        string
	Storage     string
	Target      string
	Full        bool
}

func (c *Client) cluster() *proxmox.Cluster {
	return (&proxmox.Cluster{}).New(c.api)
}

// Version returns the Proxmox VE version, for example "9.1.2".
func (c *Client) Version(ctx context.Context) (string, error) {
	v, err := c.api.Version(ctx)
	if err != nil {
		return "", fmt.Errorf("fetching Proxmox VE version: %w", err)
	}
	return v.Version, nil
}

// TemplateTag marks the templates that "garm-provider-proxmox init" builds.
const TemplateTag = "garm-template"

// Guests lists the VMs and containers the token can see, on all nodes.
func (c *Client) Guests(ctx context.Context) ([]Guest, error) {
	rs, err := c.cluster().Resources(ctx, "vm")
	if err != nil {
		return nil, fmt.Errorf("listing cluster resources: %w", err)
	}
	out := make([]Guest, 0, len(rs))
	for _, r := range rs {
		if r == nil || (r.Type != "qemu" && r.Type != "lxc") {
			continue
		}
		out = append(out, Guest{
			VMID:     int(r.VMID), //nolint:gosec // VMIDs stay below 1e9
			Type:     r.Type,
			Name:     r.Name,
			Node:     r.Node,
			Status:   r.Status,
			Pool:     r.Pool,
			Template: r.Template == 1,
			Tags:     SplitTags(r.Tags),
		})
	}

	// /cluster/resources takes the name, status and template flag of a VM
	// from the statistics that pvestatd publishes about every 10 seconds;
	// tags come from the VM config. A VM created since the last update has
	// no name yet (Proxmox never reports an empty name otherwise), so read
	// these fields from the VM itself. Templates built by init are read too:
	// init renames them and converts them to templates just before it ends,
	// and a second run, or the first runner, can follow within seconds.
	kept := out[:0]
	for _, g := range out {
		if g.Type == "qemu" && (g.Name == "" || g.HasTag(TemplateTag)) {
			vm, err := c.VM(ctx, g.Node, g.VMID)
			if IsNotFound(err) {
				continue // deleted since the listing
			}
			if err != nil {
				return nil, err
			}
			g.Status = vm.Status
			if vm.Config != nil {
				g.Name = vm.Config.Name
				g.Template = bool(vm.Config.Template)
			}
		}
		kept = append(kept, g)
	}
	return kept, nil
}

// Status returns the current status of a VM ("running" or "stopped"),
// read from the node. Unlike Guests, it is never out of date.
func (c *Client) Status(ctx context.Context, node string, vmid int) (string, error) {
	var st struct {
		Status string `json:"status"`
	}
	if err := c.api.Get(ctx, fmt.Sprintf("/nodes/%s/qemu/%d/status/current", node, vmid), &st); err != nil {
		return "", fmt.Errorf("reading the status of VM %d: %w", vmid, err)
	}
	return st.Status, nil
}

// Nodes lists the cluster nodes.
func (c *Client) Nodes(ctx context.Context) ([]Node, error) {
	ns, err := c.api.Nodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing nodes: %w", err)
	}
	out := make([]Node, 0, len(ns))
	for _, n := range ns {
		if n == nil {
			continue
		}
		out = append(out, Node{
			Name:   n.Node,
			Online: n.Status == "online",
			Mem:    n.Mem,
			MaxMem: n.MaxMem,
		})
	}
	return out, nil
}

// VMIDFree reports whether vmid is unused in the whole cluster at the time
// of the call, including by guests the token cannot see.
func (c *Client) VMIDFree(ctx context.Context, vmid int) (bool, error) {
	ok, err := c.cluster().CheckID(ctx, vmid)
	if err != nil {
		return false, fmt.Errorf("checking VMID %d: %w", vmid, err)
	}
	return ok, nil
}

// Clone clones the VM or template srcVMID on node and waits for the task.
func (c *Client) Clone(ctx context.Context, node string, srcVMID int, spec CloneSpec) error {
	opts := &proxmox.VirtualMachineCloneOptions{
		NewID:       spec.NewID,
		Name:        spec.Name,
		Description: spec.Description,
		Pool:        spec.Pool,
		Target:      spec.Target,
	}
	if spec.Full {
		opts.Full = proxmox.IntOrBool(true)
		opts.Storage = spec.Storage
	}
	_, task, err := c.api.NodeRef(node).VirtualMachineRef(srcVMID).Clone(ctx, opts)
	if err != nil {
		return fmt.Errorf("cloning VM %d to %d: %w", srcVMID, spec.NewID, err)
	}
	if err := c.wait(ctx, task, CloneTimeout); err != nil {
		return fmt.Errorf("cloning VM %d to %d: %w", srcVMID, spec.NewID, err)
	}
	return nil
}

// VM returns the state and configuration of a VM.
func (c *Client) VM(ctx context.Context, node string, vmid int) (*VM, error) {
	vm, err := c.api.NodeRef(node).VirtualMachine(ctx, vmid)
	if err != nil {
		return nil, fmt.Errorf("reading VM %d: %w", vmid, err)
	}
	return &VM{
		Node:      node,
		VMID:      vmid,
		Status:    vm.Status,
		QMPStatus: vm.QMPStatus,
		Lock:      vm.Lock,
		Config:    vm.VirtualMachineConfig,
	}, nil
}

// SetConfig updates VM options synchronously. Keys in del are removed.
func (c *Client) SetConfig(ctx context.Context, node string, vmid int, set map[string]string, del []string) error {
	opts := make([]proxmox.VirtualMachineOption, 0, len(set)+1)
	for k, v := range set {
		opts = append(opts, proxmox.VirtualMachineOption{Name: k, Value: v})
	}
	if len(del) > 0 {
		opts = append(opts, proxmox.VirtualMachineOption{Name: "delete", Value: strings.Join(del, ",")})
	}
	if len(opts) == 0 {
		return nil
	}
	if err := c.api.NodeRef(node).VirtualMachineRef(vmid).ConfigSync(ctx, opts...); err != nil {
		return fmt.Errorf("updating VM %d config: %w", vmid, err)
	}
	return nil
}

// ResizeDisk grows a disk to size (for example "32G").
func (c *Client) ResizeDisk(ctx context.Context, node string, vmid int, disk, size string) error {
	task, err := c.api.NodeRef(node).VirtualMachineRef(vmid).ResizeDisk(ctx, disk, size)
	if err != nil {
		return fmt.Errorf("resizing %s of VM %d: %w", disk, vmid, err)
	}
	if err := c.wait(ctx, task, ResizeTimeout); err != nil {
		return fmt.Errorf("resizing %s of VM %d: %w", disk, vmid, err)
	}
	return nil
}

// Start starts a VM and waits for the task.
func (c *Client) Start(ctx context.Context, node string, vmid int) error {
	task, err := c.api.NodeRef(node).VirtualMachineRef(vmid).Start(ctx)
	if err != nil {
		return fmt.Errorf("starting VM %d: %w", vmid, err)
	}
	if err := c.wait(ctx, task, StartTimeout); err != nil {
		return fmt.Errorf("starting VM %d: %w", vmid, err)
	}
	return nil
}

// Stop stops a VM immediately (like pulling the plug) and waits.
func (c *Client) Stop(ctx context.Context, node string, vmid int) error {
	task, err := c.api.NodeRef(node).VirtualMachineRef(vmid).Stop(ctx)
	if err != nil {
		return fmt.Errorf("stopping VM %d: %w", vmid, err)
	}
	if err := c.wait(ctx, task, StopTimeout); err != nil {
		return fmt.Errorf("stopping VM %d: %w", vmid, err)
	}
	return nil
}

// Shutdown asks the guest OS to shut down and waits.
func (c *Client) Shutdown(ctx context.Context, node string, vmid int) error {
	task, err := c.api.NodeRef(node).VirtualMachineRef(vmid).Shutdown(ctx)
	if err != nil {
		return fmt.Errorf("shutting down VM %d: %w", vmid, err)
	}
	if err := c.wait(ctx, task, StopTimeout); err != nil {
		return fmt.Errorf("shutting down VM %d: %w", vmid, err)
	}
	return nil
}

// Delete destroys a stopped VM, its disks and its references in backup
// jobs, replication jobs and HA, then waits.
func (c *Client) Delete(ctx context.Context, node string, vmid int) error {
	task, err := c.api.NodeRef(node).VirtualMachineRef(vmid).Delete(ctx, &proxmox.VirtualMachineDeleteOptions{
		Purge:                    proxmox.IntOrBool(true),
		DestroyUnreferencedDisks: proxmox.IntOrBool(true),
	})
	if err != nil {
		return fmt.Errorf("deleting VM %d: %w", vmid, err)
	}
	if err := c.wait(ctx, task, DeleteTimeout); err != nil {
		return fmt.Errorf("deleting VM %d: %w", vmid, err)
	}
	return nil
}

// UploadISO uploads data as an ISO image named filename to storage on node.
func (c *Client) UploadISO(ctx context.Context, node, storage, filename string, data []byte) error {
	task, err := c.api.NodeRef(node).StorageRef(storage).UploadString("iso", filename, string(data))
	if err != nil {
		return fmt.Errorf("uploading %s to %s on %s: %w", filename, storage, node, err)
	}
	if err := c.wait(ctx, task, UploadTimeout); err != nil {
		return fmt.Errorf("uploading %s to %s on %s: %w", filename, storage, node, err)
	}
	return nil
}

// DeleteVolume deletes a storage volume such as "local:iso/name.iso".
func (c *Client) DeleteVolume(ctx context.Context, node, storage, volid string) error {
	task, err := c.api.NodeRef(node).StorageRef(storage).DeleteContent(ctx, volid)
	if err != nil {
		return fmt.Errorf("deleting volume %s on %s: %w", volid, node, err)
	}
	if err := c.wait(ctx, task, DeleteTimeout); err != nil {
		return fmt.Errorf("deleting volume %s on %s: %w", volid, node, err)
	}
	return nil
}

// GuestAddresses returns the IP addresses reported by the QEMU guest agent,
// without loopback and link-local addresses. It fails if the agent does not
// answer.
func (c *Client) GuestAddresses(ctx context.Context, node string, vmid int) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, AgentTimeout)
	defer cancel()
	ifaces, err := c.api.NodeRef(node).VirtualMachineRef(vmid).AgentGetNetworkIFaces(ctx)
	if err != nil {
		return nil, fmt.Errorf("querying guest agent of VM %d: %w", vmid, err)
	}
	var out []string
	for _, iface := range ifaces {
		if iface == nil {
			continue
		}
		for _, a := range iface.IPAddresses {
			if a == nil {
				continue
			}
			ip := net.ParseIP(a.IPAddress)
			if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
				continue
			}
			out = append(out, ip.String())
		}
	}
	return out, nil
}

// wait waits for task. A nil task or a task without UPID (older API
// versions answer some calls synchronously) is a no-op.
func (c *Client) wait(ctx context.Context, task *proxmox.Task, max time.Duration) error {
	if task == nil || task.UPID == "" {
		return nil
	}
	return task.Wait(ctx, TaskPollInterval, max)
}

// SplitTags splits a Proxmox tag list. Proxmox accepts ";", "," and spaces
// as separators.
func SplitTags(s string) []string {
	fields := strings.FieldsFunc(s, func(r rune) bool {
		return r == ';' || r == ',' || r == ' '
	})
	out := fields[:0]
	for _, f := range fields {
		if f != "" {
			out = append(out, f)
		}
	}
	return out
}

// IsNotFound reports whether err means the VM or volume does not exist.
func IsNotFound(err error) bool {
	if err == nil {
		return false
	}
	if apiErr, ok := proxmox.AsAPIError(err); ok && apiErr.StatusCode == http.StatusNotFound {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "does not exist") || strings.Contains(msg, "no such vm")
}

// IsVMIDConflict reports whether err means the requested VMID is already
// used by another guest.
func IsVMIDConflict(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "already exists") || strings.Contains(msg, "already in use")
}

// IsLinkedCloneUnsupported reports whether a clone failed because the
// template disk is on a storage that cannot hold linked clones, like LVM.
// Proxmox VE checks it before it creates anything.
func IsLinkedCloneUnsupported(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "linked clone feature is not supported")
}

// IsForbidden reports whether err is a permission error.
func IsForbidden(err error) bool {
	if err == nil {
		return false
	}
	return proxmox.IsForbidden(err) || errors.Is(err, proxmox.ErrNotAuthorized)
}
