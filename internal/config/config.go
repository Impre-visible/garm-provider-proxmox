// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

// Package config loads and validates the TOML configuration file of
// garm-provider-proxmox.
package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// Clone modes.
const (
	CloneLinked = "linked"
	CloneFull   = "full"
)

// Cloud-init injection methods.
const (
	CloudInitISO     = "iso"
	CloudInitSnippet = "snippet"
)

// DefaultImage is the pool image value that selects the template configured
// in [vm].template.
const DefaultImage = "default"

// DefaultFlavor is the pool flavor value that keeps the template hardware
// when no [flavors.default] section exists.
const DefaultFlavor = "default"

const (
	defaultCloudInitStorage = "local"
	defaultSnippetsDir      = "/var/lib/vz/snippets"
	defaultSSHUser          = "root"
	defaultSSHPort          = 22
	defaultRequestTimeout   = 60
	defaultLogLevel         = "info"

	minVMID = 100
	maxVMID = 999999999
)

var (
	// tokenIDRe matches "user@realm!tokenname".
	tokenIDRe = regexp.MustCompile(`^[^\s@!]+@[A-Za-z][A-Za-z0-9.\-_]+![A-Za-z][A-Za-z0-9.\-_]+$`)
	// identRe matches Proxmox identifiers such as node, storage, pool and
	// bridge names.
	identRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.\-_]*$`)
)

// Config is the provider configuration file.
type Config struct {
	// LogLevel is one of debug, info, warn or error. Logs always go to stderr.
	LogLevel string `toml:"log_level" json:"log_level,omitempty" jsonschema:"enum=debug,enum=info,enum=warn,enum=error,description=Log level. Logs are written to stderr."`
	// LogFile, when set, also appends logs to this file. GARM discards the
	// stderr of successful calls, so this helps when debugging.
	LogFile string `toml:"log_file" json:"log_file,omitempty" jsonschema:"description=Optional file that logs are appended to, in addition to stderr."`

	Proxmox   Proxmox           `toml:"proxmox" json:"proxmox" jsonschema:"required"`
	VM        VM                `toml:"vm" json:"vm" jsonschema:"required"`
	CloudInit CloudInit         `toml:"cloud_init" json:"cloud_init"`
	Flavors   map[string]Flavor `toml:"flavors" json:"flavors,omitempty" jsonschema:"description=Named VM sizes. A pool selects one with its flavor field."`
}

// Proxmox holds the API connection settings.
type Proxmox struct {
	// APIURL is the URL of the Proxmox VE API, for example
	// https://pve1.example.lan:8006. The /api2/json suffix is optional.
	APIURL string `toml:"api_url" json:"api_url" jsonschema:"required,description=URL of the Proxmox VE API. The /api2/json suffix is optional."`
	// TokenID is the API token ID, in the form user@realm!tokenname.
	TokenID string `toml:"token_id" json:"token_id" jsonschema:"required,description=API token ID (user@realm!tokenname)."`
	// TokenSecret is the API token secret. Prefer TokenSecretFile.
	TokenSecret string `toml:"token_secret" json:"token_secret,omitempty" jsonschema:"description=API token secret. Prefer token_secret_file."`
	// TokenSecretFile is a file that contains the API token secret.
	TokenSecretFile string `toml:"token_secret_file" json:"token_secret_file,omitempty" jsonschema:"description=File that contains the API token secret."`
	// InsecureSkipVerify disables TLS certificate verification.
	InsecureSkipVerify bool `toml:"insecure_skip_verify" json:"insecure_skip_verify,omitempty" jsonschema:"description=Disable TLS certificate verification. Use ca_cert_file instead when possible."`
	// CACertFile is a PEM file with the CA that signed the Proxmox
	// certificate.
	CACertFile string `toml:"ca_cert_file" json:"ca_cert_file,omitempty" jsonschema:"description=PEM file with the CA that signed the Proxmox API certificate."`
	// TLSFingerprint pins the SHA-256 fingerprint of the Proxmox API
	// certificate, as shown in the node's Certificates panel. The
	// certificate is then accepted whoever signed it.
	TLSFingerprint string `toml:"tls_fingerprint" json:"tls_fingerprint,omitempty" jsonschema:"description=SHA-256 fingerprint of the Proxmox API certificate (hex with or without colons). Replaces CA verification."`
	// RequestTimeoutSeconds bounds a single API request.
	RequestTimeoutSeconds int `toml:"request_timeout_seconds" json:"request_timeout_seconds,omitempty" jsonschema:"minimum=1,description=Timeout of a single API request in seconds (default 60)."`
}

// VM holds the placement and hardware settings of the runner VMs.
type VM struct {
	// Nodes restricts the nodes runners may be created on. Empty means every
	// online node of the cluster.
	Nodes []string `toml:"nodes" json:"nodes,omitempty" jsonschema:"description=Nodes runners may be created on. Empty means all online nodes."`
	// Template is the template (name or VMID) used when a pool sets its image
	// to "default".
	Template string `toml:"template" json:"template,omitempty" jsonschema:"description=Template name or VMID used when a pool image is 'default'."`
	// VMIDMin and VMIDMax bound the VMIDs the provider allocates. The
	// provider never creates, changes or deletes a VM outside this range.
	VMIDMin int `toml:"vmid_min" json:"vmid_min" jsonschema:"required,minimum=100,description=First VMID the provider may use."`
	VMIDMax int `toml:"vmid_max" json:"vmid_max" jsonschema:"required,minimum=100,description=Last VMID the provider may use."`
	// Pool is the Proxmox resource pool runner VMs are added to.
	Pool string `toml:"pool" json:"pool,omitempty" jsonschema:"description=Proxmox resource pool that runner VMs are added to."`
	// Storage is the target storage of full clones. Linked clones always
	// live on the storage of the template.
	Storage string `toml:"storage" json:"storage,omitempty" jsonschema:"description=Target storage for full clones. Linked clones stay on the template storage."`
	// Bridge replaces the bridge of net0. Empty keeps the template network.
	Bridge string `toml:"bridge" json:"bridge,omitempty" jsonschema:"description=Bridge for net0. Empty keeps the template network settings."`
	// VLAN is the VLAN tag of net0. 0 means untagged.
	VLAN int `toml:"vlan" json:"vlan,omitempty" jsonschema:"minimum=0,maximum=4094,description=VLAN tag for net0 (0 means untagged)."`
	// CloneMode is "linked" (fast, needs a template) or "full".
	CloneMode string `toml:"clone_mode" json:"clone_mode,omitempty" jsonschema:"enum=linked,enum=full,description=Clone mode (default linked)."`
	// CrossNodeClone allows cloning a template to another node of the
	// cluster. This only works when the template disks are on shared
	// storage.
	CrossNodeClone bool `toml:"cross_node_clone" json:"cross_node_clone,omitempty" jsonschema:"description=Clone templates to other nodes. Requires the template disks to be on shared storage."`
	// RandomMAC keeps the random MAC address that Proxmox gives net0 of
	// every clone. By default, net0 gets a MAC address derived from the
	// VMID, so that a new runner reuses the DHCP lease of the older runner
	// that had its VMID.
	RandomMAC bool `toml:"random_mac" json:"random_mac,omitempty" jsonschema:"description=Keep the random MAC address Proxmox gives each clone. By default net0 gets a MAC address derived from the VMID, so runners reuse DHCP leases."`
}

// CloudInit holds the settings used to inject the cloud-init user data.
type CloudInit struct {
	// Method is "iso" (a NoCloud ISO uploaded through the API) or "snippet"
	// (a snippet file written over SSH and referenced with cicustom).
	Method string `toml:"method" json:"method,omitempty" jsonschema:"enum=iso,enum=snippet,description=How cloud-init user data reaches the VM (default iso)."`
	// Storage is the storage that receives the ISO (content type "iso") or
	// the snippet (content type "snippets").
	Storage string `toml:"storage" json:"storage,omitempty" jsonschema:"description=Storage for the ISO or snippet files (default local)."`
	// SnippetsDir is the directory of the snippets storage on the nodes.
	SnippetsDir string `toml:"snippets_dir" json:"snippets_dir,omitempty" jsonschema:"description=Snippets directory on the nodes (default /var/lib/vz/snippets)."`
	// SSH is used by the snippet method only.
	SSH SSH `toml:"ssh" json:"ssh,omitempty"`
}

// SSH holds the settings used to write snippets on the nodes.
type SSH struct {
	User           string            `toml:"user" json:"user,omitempty" jsonschema:"description=SSH user (default root)."`
	Port           int               `toml:"port" json:"port,omitempty" jsonschema:"minimum=1,maximum=65535,description=SSH port (default 22)."`
	PrivateKeyFile string            `toml:"private_key_file" json:"private_key_file,omitempty" jsonschema:"description=Private key used to log in to the nodes."`
	KnownHostsFile string            `toml:"known_hosts_file" json:"known_hosts_file,omitempty" jsonschema:"description=known_hosts file used to verify the node host keys."`
	Hosts          map[string]string `toml:"hosts" json:"hosts,omitempty" jsonschema:"description=Node name to SSH address. Defaults to the node name."`
}

// Flavor is a named VM size. A zero value keeps the template setting.
type Flavor struct {
	Cores    int `toml:"cores" json:"cores,omitempty" jsonschema:"minimum=0,description=Number of vCPU cores (0 keeps the template value)."`
	MemoryMB int `toml:"memory_mb" json:"memory_mb,omitempty" jsonschema:"minimum=0,description=Memory in MiB (0 keeps the template value)."`
	DiskGB   int `toml:"disk_gb" json:"disk_gb,omitempty" jsonschema:"minimum=0,description=Minimum boot disk size in GiB. Disks are grown, never shrunk (0 keeps the template size)."`
}

// Load reads, defaults and validates the configuration file at path.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading config file: %w", err)
	}
	return Parse(data)
}

// Parse decodes, defaults and validates a configuration document. Token
// secret files are read here so that a missing file is reported early.
func Parse(data []byte) (*Config, error) {
	return ParseIn(data, "")
}

// ParseIn is Parse for a configuration that will be used under another root
// directory: the files it names are read from root joined with their path.
// The install command uses it to check, on the Proxmox host, the files it
// prepares for the GARM container.
func ParseIn(data []byte, root string) (*Config, error) {
	var cfg Config
	md, err := toml.Decode(string(data), &cfg)
	if err != nil {
		return nil, fmt.Errorf("decoding config: %w", err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, 0, len(undecoded))
		for _, k := range undecoded {
			keys = append(keys, k.String())
		}
		return nil, fmt.Errorf("unknown config keys: %s", strings.Join(keys, ", "))
	}
	cfg.SetDefaults()
	if err := cfg.validate(root); err != nil {
		return nil, err
	}
	if cfg.Proxmox.TokenSecretFile != "" {
		secret, err := os.ReadFile(filepath.Join(root, cfg.Proxmox.TokenSecretFile))
		if err != nil {
			return nil, fmt.Errorf("reading proxmox.token_secret_file: %w", err)
		}
		cfg.Proxmox.TokenSecret = strings.TrimSpace(string(secret))
		if cfg.Proxmox.TokenSecret == "" {
			return nil, errors.New("proxmox.token_secret_file is empty")
		}
	}
	return &cfg, nil
}

// SetDefaults fills in the default values of unset options.
func (c *Config) SetDefaults() {
	if c.LogLevel == "" {
		c.LogLevel = defaultLogLevel
	}
	if c.Proxmox.RequestTimeoutSeconds == 0 {
		c.Proxmox.RequestTimeoutSeconds = defaultRequestTimeout
	}
	if c.VM.CloneMode == "" {
		c.VM.CloneMode = CloneLinked
	}
	if c.CloudInit.Method == "" {
		c.CloudInit.Method = CloudInitISO
	}
	if c.CloudInit.Storage == "" {
		c.CloudInit.Storage = defaultCloudInitStorage
	}
	if c.CloudInit.SnippetsDir == "" {
		c.CloudInit.SnippetsDir = defaultSnippetsDir
	}
	if c.CloudInit.SSH.User == "" {
		c.CloudInit.SSH.User = defaultSSHUser
	}
	if c.CloudInit.SSH.Port == 0 {
		c.CloudInit.SSH.Port = defaultSSHPort
	}
}

// Validate checks the configuration. It never includes secret values in the
// returned error.
func (c *Config) Validate() error {
	return c.validate("")
}

// validate checks the configuration; the files it names are looked up
// under root.
func (c *Config) validate(root string) error {
	var errs []error
	add := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf(format, args...))
	}

	switch c.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		add("log_level must be one of debug, info, warn, error")
	}

	// [proxmox]
	p := c.Proxmox
	if p.APIURL == "" {
		add("proxmox.api_url is required")
	} else if _, err := NormalizeAPIURL(p.APIURL); err != nil {
		add("proxmox.api_url: %v", err)
	}
	if p.TokenID == "" {
		add("proxmox.token_id is required")
	} else if !tokenIDRe.MatchString(p.TokenID) {
		add("proxmox.token_id must look like user@realm!tokenname")
	}
	switch {
	case p.TokenSecret == "" && p.TokenSecretFile == "":
		add("one of proxmox.token_secret or proxmox.token_secret_file is required")
	case p.TokenSecret != "" && p.TokenSecretFile != "":
		add("proxmox.token_secret and proxmox.token_secret_file are mutually exclusive")
	}
	tlsModes := 0
	for _, set := range []bool{p.InsecureSkipVerify, p.CACertFile != "", p.TLSFingerprint != ""} {
		if set {
			tlsModes++
		}
	}
	if tlsModes > 1 {
		add("proxmox.insecure_skip_verify, proxmox.ca_cert_file and proxmox.tls_fingerprint are mutually exclusive")
	}
	if p.TLSFingerprint != "" {
		if _, err := ParseFingerprint(p.TLSFingerprint); err != nil {
			add("proxmox.tls_fingerprint: %v", err)
		}
	}
	if p.CACertFile != "" {
		if _, err := os.Stat(filepath.Join(root, p.CACertFile)); err != nil {
			add("proxmox.ca_cert_file: %v", err)
		}
	}
	if p.RequestTimeoutSeconds < 1 {
		add("proxmox.request_timeout_seconds must be at least 1")
	}

	// [vm]
	v := c.VM
	for _, n := range v.Nodes {
		if !identRe.MatchString(n) {
			add("vm.nodes: invalid node name %q", n)
		}
	}
	if v.VMIDMin == 0 || v.VMIDMax == 0 {
		add("vm.vmid_min and vm.vmid_max are required")
	} else {
		if v.VMIDMin < minVMID || v.VMIDMax > maxVMID {
			add("vm.vmid_min and vm.vmid_max must be between %d and %d", minVMID, maxVMID)
		}
		if v.VMIDMin > v.VMIDMax {
			add("vm.vmid_min must not be greater than vm.vmid_max")
		}
		// The MAC address derived from the VMID holds its last 24 bits.
		if !v.RandomMAC && v.VMIDMax-v.VMIDMin >= 1<<24 {
			add("a range of more than %d VMIDs needs vm.random_mac = true", 1<<24)
		}
	}
	for name, val := range map[string]string{"vm.pool": v.Pool, "vm.storage": v.Storage, "vm.bridge": v.Bridge} {
		if val != "" && !identRe.MatchString(val) {
			add("%s: invalid value %q", name, val)
		}
	}
	if v.VLAN < 0 || v.VLAN > 4094 {
		add("vm.vlan must be between 0 and 4094")
	}
	if v.VLAN != 0 && v.Bridge == "" {
		add("vm.vlan requires vm.bridge")
	}
	if v.CloneMode != CloneLinked && v.CloneMode != CloneFull {
		add("vm.clone_mode must be %q or %q", CloneLinked, CloneFull)
	}

	// [cloud_init]
	ci := c.CloudInit
	if !identRe.MatchString(ci.Storage) {
		add("cloud_init.storage: invalid value %q", ci.Storage)
	}
	switch ci.Method {
	case CloudInitISO:
	case CloudInitSnippet:
		if !strings.HasPrefix(ci.SnippetsDir, "/") || strings.ContainsAny(ci.SnippetsDir, "'\"\\$`\n ") {
			add("cloud_init.snippets_dir must be an absolute path without spaces or quotes")
		}
		if ci.SSH.PrivateKeyFile == "" {
			add("cloud_init.ssh.private_key_file is required with the snippet method")
		}
		if ci.SSH.KnownHostsFile == "" {
			add("cloud_init.ssh.known_hosts_file is required with the snippet method")
		}
		if ci.SSH.Port < 1 || ci.SSH.Port > 65535 {
			add("cloud_init.ssh.port must be between 1 and 65535")
		}
	default:
		add("cloud_init.method must be %q or %q", CloudInitISO, CloudInitSnippet)
	}

	// [flavors]
	for _, name := range sortedKeys(c.Flavors) {
		f := c.Flavors[name]
		if f.Cores < 0 || f.MemoryMB < 0 || f.DiskGB < 0 {
			add("flavors.%s: values must not be negative", name)
		}
		if f.MemoryMB != 0 && f.MemoryMB < 16 {
			add("flavors.%s: memory_mb must be at least 16", name)
		}
	}

	return errors.Join(errs...)
}

// RequestTimeout returns the API request timeout.
func (c *Config) RequestTimeout() time.Duration {
	return time.Duration(c.Proxmox.RequestTimeoutSeconds) * time.Second
}

// InRange reports whether vmid is inside the configured VMID range.
func (c *Config) InRange(vmid int) bool {
	return vmid >= c.VM.VMIDMin && vmid <= c.VM.VMIDMax
}

// ResolveTemplate maps a pool image to a template reference (a name or a
// VMID).
func (c *Config) ResolveTemplate(image string) (string, error) {
	image = strings.TrimSpace(image)
	if image == "" || image == DefaultImage {
		if c.VM.Template == "" {
			return "", fmt.Errorf("pool image is %q but vm.template is not set in the provider config", DefaultImage)
		}
		return c.VM.Template, nil
	}
	return image, nil
}

// ResolveFlavor returns the flavor named by a pool. The "default" flavor
// keeps the template hardware unless [flavors.default] exists.
func (c *Config) ResolveFlavor(name string) (Flavor, error) {
	name = strings.TrimSpace(name)
	if f, ok := c.Flavors[name]; ok {
		return f, nil
	}
	if name == "" || name == DefaultFlavor {
		return Flavor{}, nil
	}
	known := sortedKeys(c.Flavors)
	if !slices.Contains(known, DefaultFlavor) {
		known = append(known, DefaultFlavor)
	}
	return Flavor{}, fmt.Errorf("unknown flavor %q (known flavors: %s)", name, strings.Join(known, ", "))
}

// NormalizeAPIURL returns the API base URL with the /api2/json suffix.
func NormalizeAPIURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", fmt.Errorf("invalid URL: %w", err)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return "", errors.New("the scheme must be https or http")
	}
	if u.Host == "" {
		return "", errors.New("missing host")
	}
	if u.User != nil {
		return "", errors.New("credentials must not be part of the URL")
	}
	path := strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(path, "/api2/json") {
		path += "/api2/json"
	}
	u.Path = path
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

// ParseFingerprint parses a SHA-256 certificate fingerprint written as 64
// hexadecimal digits, optionally separated by colons.
func ParseFingerprint(s string) ([]byte, error) {
	h := strings.ReplaceAll(strings.TrimSpace(s), ":", "")
	b, err := hex.DecodeString(h)
	if err != nil || len(b) != sha256.Size {
		return nil, errors.New("must be a SHA-256 fingerprint: 64 hexadecimal digits, optionally separated by colons")
	}
	return b, nil
}

// FormatFingerprint writes a SHA-256 fingerprint like Proxmox does
// ("AB:CD:...").
func FormatFingerprint(b []byte) string {
	parts := make([]string, len(b))
	for i, c := range b {
		parts[i] = fmt.Sprintf("%02X", c)
	}
	return strings.Join(parts, ":")
}

// ParseVMID parses s as a VMID. It returns false if s is not a number.
func ParseVMID(s string) (int, bool) {
	id, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || id < minVMID || id > maxVMID {
		return 0, false
	}
	return id, true
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
