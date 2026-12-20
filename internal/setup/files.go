// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The garm-provider-proxmox Authors

package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"text/template"

	"github.com/Impre-visible/garm-provider-proxmox/internal/config"
	"github.com/Impre-visible/garm-provider-proxmox/internal/pve"
	"github.com/Impre-visible/garm-provider-proxmox/internal/version"
)

// defaultFlavors are written when the configuration has none.
var defaultFlavors = map[string]config.Flavor{
	"small":  {Cores: 2, MemoryMB: 4096, DiskGB: 20},
	"medium": {Cores: 4, MemoryMB: 8192, DiskGB: 40},
	"large":  {Cores: 8, MemoryMB: 16384, DiskGB: 80},
}

// providerConfig returns the provider configuration: the settings of an
// earlier configuration file, updated with the results of this run.
func (s *session) providerConfig() config.Config {
	var c config.Config
	if s.existing != nil {
		c = *s.existing
	}
	p := &c.Proxmox
	p.APIURL = strings.TrimSuffix(s.providerURL, "/api2/json")
	p.TokenID = s.tokenID
	p.TokenSecret = ""
	p.TokenSecretFile = s.o.TokenSecretFile
	p.CACertFile, p.TLSFingerprint, p.InsecureSkipVerify = "", "", false
	switch {
	case s.tls.caPEM != nil:
		p.CACertFile = s.o.CACertOut
	case s.tls.fingerprint != "":
		p.TLSFingerprint = s.tls.fingerprint
	}

	v := &c.VM
	v.Nodes = slices.Clone(s.nodes)
	v.Template = s.image.Template
	v.VMIDMin, v.VMIDMax = s.vmidMin, s.vmidMax
	v.Pool = s.pool
	v.Bridge, v.VLAN = s.bridge, s.vlan
	v.CrossNodeClone = s.crossNode
	if !linkedClones(s.diskStorage.Type) {
		v.CloneMode = config.CloneFull
	}

	if c.CloudInit.Method != config.CloudInitSnippet {
		c.CloudInit.Method = config.CloudInitISO
		c.CloudInit.Storage = s.isoStorage
	}
	if len(c.Flavors) == 0 {
		c.Flavors = maps.Clone(defaultFlavors)
	}
	c.SetDefaults()
	return c
}

// writeFiles writes the CA certificate and the provider configuration.
// The token secret was saved when the token was created.
func (s *session) writeFiles(_ context.Context) error {
	s.ui.Step("Writing %s", s.o.ConfigFile)
	if s.tls.caPEM != nil {
		if err := writeFileAtomic(s.file(s.o.CACertOut), s.tls.caPEM, 0o644); err != nil {
			return fmt.Errorf("writing the CA certificate: %w", err)
		}
		s.ui.Info("CA certificate copied to %s", s.o.CACertOut)
	}
	c := s.providerConfig()
	data, err := renderConfig(c, s.env.Now().UTC().Format("2006-01-02"))
	if err != nil {
		return err
	}
	if _, err := config.ParseIn(data, s.o.FileRoot); err != nil {
		return fmt.Errorf("the generated configuration is invalid (please report this bug): %w", err)
	}
	if err := writeFileAtomic(s.file(s.o.ConfigFile), data, 0o640); err != nil {
		return err
	}
	return nil
}

// verify connects exactly like the provider will, with the new
// configuration and token, and checks that the templates are visible.
func (s *session) verify(ctx context.Context) error {
	s.ui.Step("Checking the configuration with the provider token")
	data, err := os.ReadFile(s.file(s.o.ConfigFile))
	if err != nil {
		return err
	}
	cfg, err := config.ParseIn(data, s.o.FileRoot)
	if err != nil {
		return err
	}
	caFile := ""
	if cfg.Proxmox.CACertFile != "" {
		caFile = s.file(cfg.Proxmox.CACertFile)
	}
	apiURL, err := config.NormalizeAPIURL(cfg.Proxmox.APIURL)
	if err != nil {
		return err
	}
	c, err := pve.New(pve.Options{
		URL: apiURL, TokenID: cfg.Proxmox.TokenID, TokenSecret: cfg.Proxmox.TokenSecret,
		InsecureSkipVerify: cfg.Proxmox.InsecureSkipVerify, CACertFile: caFile,
		TLSFingerprint: cfg.Proxmox.TLSFingerprint, Timeout: cfg.RequestTimeout(), UserAgent: version.UserAgent(),
	})
	if err != nil {
		return err
	}
	if _, err := c.Version(ctx); err != nil {
		return fmt.Errorf("the provider cannot connect to %s with the new configuration: %w", cfg.Proxmox.APIURL, err)
	}
	guests, err := c.Guests(ctx)
	if err != nil {
		return fmt.Errorf("the provider token cannot list the VMs: %w", err)
	}
	for node, id := range s.templates {
		if !slices.ContainsFunc(guests, func(g pve.Guest) bool { return g.VMID == id && g.Template }) {
			return fmt.Errorf("the provider token cannot see template %d on %s: check its permissions", id, node)
		}
	}
	s.ui.Info("the provider can connect and sees the template")
	return nil
}

func (s *session) printSummary() {
	var tmpl []string
	for _, node := range slices.Sorted(maps.Keys(s.templates)) {
		tmpl = append(tmpl, fmt.Sprintf("VMID %d on %s", s.templates[node], node))
	}
	out := s.env.Stdout
	fmt.Fprintf(out, `
The GARM Proxmox Provider is set up.

  Configuration: %s
  API token:     %s (secret in %s)
  Template:      %s (%s)
  Runner VMs:    VMIDs %d-%d, pool %s, bridge %s

Add this provider to the GARM configuration (config.toml), then restart GARM:

[[provider]]
name = "proxmox"
provider_type = "external"
description = "Proxmox VE runners"
  [provider.external]
  config_file = %s
  provider_executable = %s
  interface_version = "v0.1.1"

Then create a pool that uses it, for example:

  garm-cli pool add --repo <repository ID> --provider-name proxmox \
    --image default --flavor small --os-type linux --os-arch amd64 \
    --tags proxmox --min-idle-runners 0 --max-runners 4 --enabled

Run "garm-provider-proxmox init" again at any time: it keeps what is
already in place.
`, s.o.ConfigFile, s.tokenID, s.o.TokenSecretFile, s.image.Template, strings.Join(tmpl, ", "),
		s.vmidMin, s.vmidMax, s.pool, s.bridge, tomlString(s.o.ConfigFile), tomlString(s.o.ProviderExecPath))
}

// tomlString quotes s as a TOML basic string (JSON escapes are valid TOML).
func tomlString(s string) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return strings.TrimSpace(b.String())
}

// tomlKey writes a TOML key: bare when it can be, quoted otherwise.
func tomlKey(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") == "" {
		return s
	}
	return tomlString(s)
}

func tomlList(list []string) string {
	q := make([]string, len(list))
	for i, s := range list {
		q[i] = tomlString(s)
	}
	return "[" + strings.Join(q, ", ") + "]"
}

var configTemplate = template.Must(template.New("config").Funcs(template.FuncMap{
	"q":    tomlString,
	"key":  tomlKey,
	"list": tomlList,
	"sorted": func(m map[string]config.Flavor) []string {
		return slices.Sorted(maps.Keys(m))
	},
	"sortedHosts": func(m map[string]string) []string {
		return slices.Sorted(maps.Keys(m))
	},
}).Parse(`# GARM Proxmox Provider configuration, written by "garm-provider-proxmox init"
# on {{.Date}}. Running init again keeps your changes to log_level, log_file,
# clone_mode, storage and the flavors. Every option is described in
# docs/configuration.md.

log_level = {{q .C.LogLevel}}
{{- if .C.LogFile}}
log_file = {{q .C.LogFile}}
{{- end}}

[proxmox]
api_url = {{q .C.Proxmox.APIURL}}
token_id = {{q .C.Proxmox.TokenID}}
token_secret_file = {{q .C.Proxmox.TokenSecretFile}}
{{- if .C.Proxmox.CACertFile}}
ca_cert_file = {{q .C.Proxmox.CACertFile}}
{{- end}}
{{- if .C.Proxmox.TLSFingerprint}}
# Pinned certificate: run init again after the certificate changes.
tls_fingerprint = {{q .C.Proxmox.TLSFingerprint}}
{{- end}}
{{- if ne .C.Proxmox.RequestTimeoutSeconds 60}}
request_timeout_seconds = {{.C.Proxmox.RequestTimeoutSeconds}}
{{- end}}

[vm]
nodes = {{list .C.VM.Nodes}}
template = {{q .C.VM.Template}}
vmid_min = {{.C.VM.VMIDMin}}
vmid_max = {{.C.VM.VMIDMax}}
pool = {{q .C.VM.Pool}}
clone_mode = {{q .C.VM.CloneMode}}
{{- if .C.VM.Storage}}
storage = {{q .C.VM.Storage}}
{{- end}}
bridge = {{q .C.VM.Bridge}}
{{- if .C.VM.VLAN}}
vlan = {{.C.VM.VLAN}}
{{- end}}
{{- if .C.VM.CrossNodeClone}}
cross_node_clone = true
{{- end}}

[cloud_init]
method = {{q .C.CloudInit.Method}}
storage = {{q .C.CloudInit.Storage}}
{{- if eq .C.CloudInit.Method "snippet"}}
snippets_dir = {{q .C.CloudInit.SnippetsDir}}

[cloud_init.ssh]
user = {{q .C.CloudInit.SSH.User}}
port = {{.C.CloudInit.SSH.Port}}
private_key_file = {{q .C.CloudInit.SSH.PrivateKeyFile}}
known_hosts_file = {{q .C.CloudInit.SSH.KnownHostsFile}}
{{- if .C.CloudInit.SSH.Hosts}}

[cloud_init.ssh.hosts]
{{- range $n := sortedHosts .C.CloudInit.SSH.Hosts}}
{{key $n}} = {{q (index $.C.CloudInit.SSH.Hosts $n)}}
{{- end}}
{{- end}}
{{- end}}

# Named VM sizes: a GARM pool picks one with --flavor. Values of 0 keep the
# template setting; disks only grow.
{{- range $name := sorted .C.Flavors}}
{{- $f := index $.C.Flavors $name}}

[flavors.{{key $name}}]
cores = {{$f.Cores}}
memory_mb = {{$f.MemoryMB}}
disk_gb = {{$f.DiskGB}}
{{- end}}
`))

func renderConfig(c config.Config, date string) ([]byte, error) {
	var b bytes.Buffer
	if err := configTemplate.Execute(&b, struct {
		C    config.Config
		Date string
	}{c, date}); err != nil {
		return nil, fmt.Errorf("rendering the configuration: %w", err)
	}
	return b.Bytes(), nil
}
